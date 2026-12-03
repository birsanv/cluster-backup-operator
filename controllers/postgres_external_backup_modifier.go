/*
Copyright 2022.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	v1beta1 "github.com/stolostron/cluster-backup-operator/api/v1beta1"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// PostgresExternalBackupModifierConfigMapName is operator-owned Velero contributor rules
	// for PostgresCluster dataSource pgbackrest (external repo restore).
	PostgresExternalBackupModifierConfigMapName = "acm-velero-restore-modifier-postgres-external-repo"

	postgresExternalBackupModifierComponentID = "cluster-backup-operator-postgres-external-repo"

	postgresClusterAPIGroup    = "postgres-operator.crunchydata.com"
	postgresClusterAPIVersion  = "v1beta1"
	postgresClusterAPIResource = "postgresclusters"

	defaultPgBackRestStanza = "db"

	// postgresRestoreBackupRepoPathSuffix is appended to active-hub repo2-path on Velero restore
	// so pgBackRest backup/WAL writes on the passive hub do not overwrite the source prefix.
	postgresRestoreBackupRepoPathSuffix = "/temp"

	pgBackRestProfileConfigMapName = "postgres-pgbackrest-profile"
	pgBackRestProfileDataKey       = "backup-target.conf"
)

var postgresClusterGVR = schema.GroupVersionResource{
	Group:    postgresClusterAPIGroup,
	Version:  postgresClusterAPIVersion,
	Resource: postgresClusterAPIResource,
}

type postgresExternalRepoSource struct {
	namespace      string
	name           string
	stanza         string
	secretName     string
	repo2Path      string
	repoName       string
	s3Bucket       string
	s3Endpoint     string
	s3Region       string
	usesGcsOrAzure bool
}

// ensurePostgresExternalBackupContributorConfigMap scans PostgresClusters for pgBackRest
// repos on external storage (S3, GCS, Azure) and maintains a Velero restore modifier
// contributor ConfigMap with spec.dataSource.pgbackrest merge patches.
func ensurePostgresExternalBackupContributorConfigMap(
	ctx context.Context,
	c client.Client,
	dyn dynamic.Interface,
	dc discovery.DiscoveryInterface,
	scheme *runtime.Scheme,
	namespace string,
	backupSchedule *v1beta1.BackupSchedule,
) error {
	logger := log.FromContext(ctx)

	if dyn == nil || dc == nil {
		return nil
	}

	if !postgresClusterCRDPresent(dc) {
		return nil
	}

	sources, err := listPostgresExternalRepoSources(ctx, dyn)
	if err != nil {
		return err
	}

	if len(sources) == 0 {
		cm := &corev1.ConfigMap{}
		key := client.ObjectKey{Name: PostgresExternalBackupModifierConfigMapName, Namespace: namespace}
		if getErr := c.Get(ctx, key, cm); getErr != nil {
			if apierrors.IsNotFound(getErr) {
				return nil
			}
			return getErr
		}
		if delErr := c.Delete(ctx, cm); delErr != nil && !apierrors.IsNotFound(delErr) {
			return delErr
		}
		logger.Info("removed postgres external backup restore modifier (no external repo clusters)")
		return nil
	}

	yamlRules, err := buildPostgresExternalBackupModifierRulesYAML(ctx, c, sources)
	if err != nil {
		return err
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      PostgresExternalBackupModifierConfigMapName,
			Namespace: namespace,
		},
	}

	mutate := func() error {
		if cm.Data == nil {
			cm.Data = make(map[string]string)
		}
		cm.Data[contributorResourceModifierDataKey] = yamlRules
		if cm.Annotations == nil {
			cm.Annotations = make(map[string]string)
		}
		cm.Annotations[BackupModifierAnnotation] = postgresExternalBackupModifierComponentID
		if cm.Labels == nil {
			cm.Labels = make(map[string]string)
		}
		cm.Labels["app.kubernetes.io/name"] = "cluster-backup-operator"
		cm.Labels["app.kubernetes.io/component"] = "velero-resource-modifier"
		cm.Labels[backupCredsClusterLabel] = "velero-restore-resource-modifiers"

		if backupSchedule != nil && scheme != nil {
			if err := ctrl.SetControllerReference(backupSchedule, cm, scheme); err != nil {
				return fmt.Errorf("set BackupSchedule owner on postgres external modifier: %w", err)
			}
		}
		return nil
	}

	result, err := controllerutil.CreateOrUpdate(ctx, c, cm, mutate)
	if err != nil {
		return err
	}
	if result != controllerutil.OperationResultNone {
		logger.Info("postgres external backup restore modifier configmap reconciled",
			"namespace", namespace,
			"name", PostgresExternalBackupModifierConfigMapName,
			"operation", result,
			"postgresClusters", len(sources),
		)
	}
	return nil
}

func postgresClusterCRDPresent(dc discovery.DiscoveryInterface) bool {
	_, err := dc.ServerResourcesForGroupVersion(
		schema.GroupVersion{Group: postgresClusterAPIGroup, Version: postgresClusterAPIVersion}.String(),
	)
	return err == nil
}

func listPostgresExternalRepoSources(
	ctx context.Context,
	dyn dynamic.Interface,
) ([]postgresExternalRepoSource, error) {
	list, err := dyn.Resource(postgresClusterGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list PostgresClusters: %w", err)
	}

	out := make([]postgresExternalRepoSource, 0)
	for i := range list.Items {
		src, ok := postgresExternalRepoFromCluster(&list.Items[i])
		if ok {
			out = append(out, src)
		}
	}
	return out, nil
}

func postgresExternalRepoFromCluster(obj *unstructured.Unstructured) (postgresExternalRepoSource, bool) {
	var zero postgresExternalRepoSource
	if obj == nil {
		return zero, false
	}

	pgbackrest, found, err := unstructured.NestedMap(obj.Object, "spec", "backups", "pgbackrest")
	if err != nil || !found || len(pgbackrest) == 0 {
		return zero, false
	}

	repoName, s3Bucket, s3Endpoint, s3Region, externalKind := externalPgBackRestRepo(pgbackrest)
	if repoName == "" {
		return zero, false
	}

	secretName := pgBackRestSecretName(pgbackrest)
	if secretName == "" {
		return zero, false
	}

	repo2Path, _, _ := unstructured.NestedString(pgbackrest, "global", "repo2-path")

	stanza, _, _ := unstructured.NestedString(obj.Object, "spec", "dataSource", "pgbackrest", "stanza")
	if stanza == "" {
		stanza = defaultPgBackRestStanza
	}

	return postgresExternalRepoSource{
		namespace:      obj.GetNamespace(),
		name:           obj.GetName(),
		stanza:         stanza,
		secretName:     secretName,
		repo2Path:      repo2Path,
		repoName:       repoName,
		s3Bucket:       s3Bucket,
		s3Endpoint:     s3Endpoint,
		s3Region:       s3Region,
		usesGcsOrAzure: externalKind != "s3",
	}, true
}

func externalPgBackRestRepo(pgbackrest map[string]interface{}) (
	repoName, bucket, endpoint, region, kind string,
) {
	repos, found, err := unstructured.NestedSlice(pgbackrest, "repos")
	if err != nil || !found {
		return "", "", "", "", ""
	}

	for _, item := range repos {
		repo, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(repo, "name")
		if name == "" {
			continue
		}
		if s3, ok := repo["s3"].(map[string]interface{}); ok && len(s3) > 0 {
			b, _, _ := unstructured.NestedString(s3, "bucket")
			e, _, _ := unstructured.NestedString(s3, "endpoint")
			r, _, _ := unstructured.NestedString(s3, "region")
			return name, b, e, r, "s3"
		}
		if gcs, ok := repo["gcs"].(map[string]interface{}); ok && len(gcs) > 0 {
			b, _, _ := unstructured.NestedString(gcs, "bucket")
			return name, b, "", "", "gcs"
		}
		if azure, ok := repo["azure"].(map[string]interface{}); ok && len(azure) > 0 {
			b, _, _ := unstructured.NestedString(azure, "container")
			return name, b, "", "", "azure"
		}
	}
	return "", "", "", "", ""
}

func pgBackRestSecretName(pgbackrest map[string]interface{}) string {
	configs, found, err := unstructured.NestedSlice(pgbackrest, "configuration")
	if err != nil || !found {
		return ""
	}
	for _, item := range configs {
		cfg, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		secret, ok := cfg["secret"].(map[string]interface{})
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(secret, "name")
		if name != "" {
			return name
		}
	}
	return ""
}

func buildPostgresExternalBackupModifierRulesYAML(
	ctx context.Context,
	c client.Client,
	sources []postgresExternalRepoSource,
) (string, error) {
	rules := make([]interface{}, 0, len(sources)+1)
	for i := range sources {
		rule, err := postgresExternalBackupModifierRule(sources[i])
		if err != nil {
			return "", err
		}
		rules = append(rules, rule)
	}

	profileRules, err := postgresProfileConfigMapModifierRules(ctx, c, sources)
	if err != nil {
		return "", err
	}
	rules = append(rules, profileRules...)

	doc := resourceModifierDocument{
		Version:               "v1",
		ResourceModifierRules: rules,
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return "", fmt.Errorf("marshal postgres external backup modifier rules: %w", err)
	}
	return string(out), nil
}

func postgresExternalBackupModifierRule(src postgresExternalRepoSource) (map[string]interface{}, error) {
	patch, err := postgresClusterRestoreMergePatch(src)
	if err != nil {
		return nil, err
	}

	nameRegex := "^" + regexp.QuoteMeta(src.name) + "$"
	rule := map[string]interface{}{
		"conditions": map[string]interface{}{
			"groupResource":       "postgresclusters.postgres-operator.crunchydata.com",
			"resourceNameRegex":   nameRegex,
			"namespaces":          []string{src.namespace},
		},
		"mergePatches": []map[string]interface{}{
			{"patchData": patch},
		},
	}
	return rule, nil
}

// postgresClusterRestoreMergePatch sets dataSource to the source repo2-path (read/restore)
// and spec.backups global repo2-path to the same path with postgresRestoreBackupRepoPathSuffix (writes).
func postgresClusterRestoreMergePatch(src postgresExternalRepoSource) (string, error) {
	dataSourcePgBackRest := map[string]interface{}{
		"stanza": src.stanza,
		"configuration": []map[string]interface{}{
			{
				"secret": map[string]interface{}{
					"name": src.secretName,
				},
			},
		},
		"repo": map[string]interface{}{
			"name": src.repoName,
		},
	}
	if src.repo2Path != "" {
		dataSourcePgBackRest["global"] = map[string]interface{}{
			"repo2-path": src.repo2Path,
		}
	}

	repo := dataSourcePgBackRest["repo"].(map[string]interface{})
	if src.s3Bucket != "" && !src.usesGcsOrAzure {
		repo["s3"] = map[string]interface{}{
			"bucket": src.s3Bucket,
		}
		if src.s3Endpoint != "" {
			repo["s3"].(map[string]interface{})["endpoint"] = src.s3Endpoint
		}
		if src.s3Region != "" {
			repo["s3"].(map[string]interface{})["region"] = src.s3Region
		}
	}

	spec := map[string]interface{}{
		"dataSource": map[string]interface{}{
			"pgbackrest": dataSourcePgBackRest,
		},
	}
	if src.repo2Path != "" {
		spec["backups"] = map[string]interface{}{
			"pgbackrest": map[string]interface{}{
				"global": map[string]interface{}{
					"repo2-path": appendPgBackRestRepoPathSuffix(src.repo2Path),
				},
			},
		}
	}

	raw, err := json.Marshal(map[string]interface{}{"spec": spec})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func appendPgBackRestRepoPathSuffix(repoPath string) string {
	return strings.TrimRight(repoPath, "/") + postgresRestoreBackupRepoPathSuffix
}

var repo2PathLinePattern = regexp.MustCompile(`(?m)^repo2-path=(.+)\s*$`)

func postgresProfileConfigMapModifierRules(
	ctx context.Context,
	c client.Client,
	sources []postgresExternalRepoSource,
) ([]interface{}, error) {
	seen := make(map[string]struct{})
	rules := make([]interface{}, 0)

	for i := range sources {
		ns := sources[i].namespace
		if _, ok := seen[ns]; ok {
			continue
		}
		seen[ns] = struct{}{}

		cm := &corev1.ConfigMap{}
		if err := c.Get(ctx, client.ObjectKey{
			Name: pgBackRestProfileConfigMapName, Namespace: ns,
		}, cm); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}

		original := cm.Data[pgBackRestProfileDataKey]
		updated, ok := rewriteProfileBackupTargetRepo2Path(original, sources[i].repo2Path)
		if !ok {
			continue
		}

		patch, err := json.Marshal(map[string]interface{}{
			"data": map[string]interface{}{
				pgBackRestProfileDataKey: updated,
			},
		})
		if err != nil {
			return nil, err
		}

		rules = append(rules, map[string]interface{}{
			"conditions": map[string]interface{}{
				"groupResource":     "configmaps",
				"resourceNameRegex": "^" + regexp.QuoteMeta(pgBackRestProfileConfigMapName) + "$",
				"namespaces":        []string{ns},
			},
			"mergePatches": []map[string]interface{}{
				{"patchData": string(patch)},
			},
		})
	}
	return rules, nil
}

func rewriteProfileBackupTargetRepo2Path(backupTargetConf, fallbackRepoPath string) (string, bool) {
	if strings.TrimSpace(backupTargetConf) == "" {
		if fallbackRepoPath == "" {
			return "", false
		}
		return fmt.Sprintf("[global]\nrepo2-path=%s\n", appendPgBackRestRepoPathSuffix(fallbackRepoPath)), true
	}

	if !repo2PathLinePattern.MatchString(backupTargetConf) {
		if fallbackRepoPath == "" {
			return "", false
		}
		return backupTargetConf + fmt.Sprintf("\nrepo2-path=%s\n", appendPgBackRestRepoPathSuffix(fallbackRepoPath)), true
	}

	out := repo2PathLinePattern.ReplaceAllStringFunc(backupTargetConf, func(line string) string {
		sub := repo2PathLinePattern.FindStringSubmatch(line)
		if len(sub) < 2 {
			return line
		}
		return "repo2-path=" + appendPgBackRestRepoPathSuffix(strings.TrimSpace(sub[1]))
	})
	return out, true
}
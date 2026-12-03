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
	"fmt"
	"sort"

	v1beta1 "github.com/stolostron/cluster-backup-operator/api/v1beta1"
	veleroapi "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// ACMRestoreResourceModifierConfigMapName is the aggregated Velero restore resource
	// modifier ConfigMap referenced on every velero.io/Restore this operator creates.
	ACMRestoreResourceModifierConfigMapName = "acm-velero-restore-resource-modifiers"

	// BackupModifierAnnotation marks contributor ConfigMaps whose rules are merged into
	// the master ConfigMap. Annotation value is a component id (ordering, logging).
	BackupModifierAnnotation = "cluster.open-cluster-management.io/backup-modifier"

	restoreResourceModifierDataKey     = "resource-modifier.yaml"
	contributorResourceModifierDataKey = "resource-modifier-rules.yaml"

	veleroRestoreModifierAggregateLabel = "aggregate"
)

// acmCoreResourceModifierRulesYAML is operator-owned Velero modifier content (Postgres shutdown).
// Velero requires exactly one key on the emitted ConfigMap (see velero/internal/resourcemodifiers).
const acmCoreResourceModifierRulesYAML = `version: v1
resourceModifierRules:
- conditions:
    groupResource: postgresclusters.postgres-operator.crunchydata.com
    resourceNameRegex: ".*"
  mergePatches:
  - patchData: |
      {
        "spec": {
          "shutdown": true
        }
      }
`

type resourceModifierDocument struct {
	Version               string        `yaml:"version"`
	ResourceModifierRules []interface{} `yaml:"resourceModifierRules"`
}

// setACMRestoreResourceModifier points a Velero Restore at the aggregated ACM modifier ConfigMap.
func setACMRestoreResourceModifier(veleroRestore *veleroapi.Restore) {
	if veleroRestore == nil {
		return
	}
	veleroRestore.Spec.ResourceModifier = &corev1.TypedLocalObjectReference{
		Kind: "ConfigMap",
		Name: ACMRestoreResourceModifierConfigMapName,
	}
}

// ensureMergedRestoreResourceModifierConfigMap builds the master Velero resource modifier
// ConfigMap from operator core rules and contributor ConfigMaps (BackupModifierAnnotation).
// When backupSchedule is set, the master ConfigMap is owned by that BackupSchedule.
func ensureMergedRestoreResourceModifierConfigMap(
	ctx context.Context,
	c client.Client,
	scheme *runtime.Scheme,
	namespace string,
	backupSchedule *v1beta1.BackupSchedule,
) error {
	logger := log.FromContext(ctx)

	mergedYAML, err := buildMergedRestoreResourceModifierYAML(ctx, c, namespace)
	if err != nil {
		return err
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ACMRestoreResourceModifierConfigMapName,
			Namespace: namespace,
		},
	}

	mutate := func() error {
		if cm.Data == nil {
			cm.Data = make(map[string]string)
		}
		cm.Data[restoreResourceModifierDataKey] = mergedYAML
		if cm.Labels == nil {
			cm.Labels = make(map[string]string)
		}
		cm.Labels["app.kubernetes.io/name"] = "cluster-backup-operator"
		cm.Labels["app.kubernetes.io/component"] = "velero-resource-modifier"
		cm.Labels["cluster.open-cluster-management.io/velero-restore-modifier"] = veleroRestoreModifierAggregateLabel
		cm.Labels[backupCredsClusterLabel] = "velero-restore-resource-modifiers"

		if backupSchedule != nil && scheme != nil {
			if err := ctrl.SetControllerReference(backupSchedule, cm, scheme); err != nil {
				return fmt.Errorf("set BackupSchedule owner on restore resource modifier configmap: %w", err)
			}
		}
		return nil
	}

	result, err := controllerutil.CreateOrUpdate(ctx, c, cm, mutate)
	if err != nil {
		return err
	}
	if result != controllerutil.OperationResultNone {
		logger.Info("velero restore resource modifier configmap reconciled",
			"namespace", namespace,
			"name", ACMRestoreResourceModifierConfigMapName,
			"operation", result,
		)
	}
	return nil
}

func buildMergedRestoreResourceModifierYAML(
	ctx context.Context,
	c client.Client,
	namespace string,
) (string, error) {
	logger := log.FromContext(ctx)

	coreRules, err := parseResourceModifierRulesYAML(acmCoreResourceModifierRulesYAML)
	if err != nil {
		return "", fmt.Errorf("parse core restore resource modifier rules: %w", err)
	}

	contributors, err := listContributorResourceModifierConfigMaps(ctx, c, namespace)
	if err != nil {
		return "", err
	}

	mergedRules := make([]interface{}, 0, len(coreRules)+len(contributors))
	mergedRules = append(mergedRules, coreRules...)

	for i := range contributors {
		cm := contributors[i]
		rules, parseErr := parseResourceModifierRulesFromConfigMapData(cm.Data)
		if parseErr != nil {
			logger.Error(parseErr, "skip contributor restore resource modifier configmap",
				"name", cm.Name,
				"namespace", cm.Namespace,
				"component", cm.Annotations[BackupModifierAnnotation],
			)
			continue
		}
		mergedRules = append(mergedRules, rules...)
	}

	doc := resourceModifierDocument{
		Version:               "v1",
		ResourceModifierRules: mergedRules,
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return "", fmt.Errorf("marshal merged restore resource modifier: %w", err)
	}
	return string(out), nil
}

func listContributorResourceModifierConfigMaps(
	ctx context.Context,
	c client.Client,
	namespace string,
) ([]corev1.ConfigMap, error) {
	cmList := &corev1.ConfigMapList{}
	if err := c.List(ctx, cmList, client.InNamespace(namespace)); err != nil {
		return nil, err
	}

	contributors := make([]corev1.ConfigMap, 0)
	for i := range cmList.Items {
		cm := cmList.Items[i]
		if cm.Name == ACMRestoreResourceModifierConfigMapName {
			continue
		}
		if cm.Annotations == nil {
			continue
		}
		if _, ok := cm.Annotations[BackupModifierAnnotation]; !ok {
			continue
		}
		contributors = append(contributors, cm)
	}

	sort.Slice(contributors, func(i, j int) bool {
		left := contributors[i].Annotations[BackupModifierAnnotation]
		right := contributors[j].Annotations[BackupModifierAnnotation]
		if left == right {
			return contributors[i].Name < contributors[j].Name
		}
		return left < right
	})
	return contributors, nil
}

func parseResourceModifierRulesFromConfigMapData(data map[string]string) ([]interface{}, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("configmap data is empty")
	}
	raw, ok := data[contributorResourceModifierDataKey]
	if !ok {
		raw, ok = data[restoreResourceModifierDataKey]
	}
	if !ok {
		return nil, fmt.Errorf(
			"missing data key %q or %q",
			contributorResourceModifierDataKey,
			restoreResourceModifierDataKey,
		)
	}
	return parseResourceModifierRulesYAML(raw)
}

func parseResourceModifierRulesYAML(raw string) ([]interface{}, error) {
	var doc resourceModifierDocument
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, err
	}
	if len(doc.ResourceModifierRules) == 0 {
		return nil, fmt.Errorf("resourceModifierRules is empty")
	}
	return doc.ResourceModifierRules, nil
}
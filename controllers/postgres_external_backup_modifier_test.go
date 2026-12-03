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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func Test_postgresExternalRepoFromCluster_s3(t *testing.T) {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("postgres-operator.crunchydata.com/v1beta1")
	obj.SetKind("PostgresCluster")
	obj.SetNamespace("multicluster-global-hub")
	obj.SetName("postgres")
	if err := unstructured.SetNestedField(obj.Object, map[string]interface{}{
		"pgbackrest": map[string]interface{}{
			"global": map[string]interface{}{
				"repo2-path": "/pgbackrest/mgh/repo2/source-id",
			},
			"configuration": []interface{}{
				map[string]interface{}{
					"secret": map[string]interface{}{
						"name": "multicluster-global-hub-pgbackrest-s3",
					},
				},
			},
			"repos": []interface{}{
				map[string]interface{}{
					"name": "repo2",
					"s3": map[string]interface{}{
						"bucket":   "vb-velero-backup",
						"endpoint": "s3.us-east-2.amazonaws.com",
						"region":   "us-east-2",
					},
				},
				map[string]interface{}{
					"name": "repo1",
					"volume": map[string]interface{}{
						"volumeClaimSpec": map[string]interface{}{},
					},
				},
			},
		},
	}, "spec", "backups"); err != nil {
		t.Fatal(err)
	}

	src, ok := postgresExternalRepoFromCluster(obj)
	if !ok {
		t.Fatal("expected external repo")
	}
	if src.secretName != "multicluster-global-hub-pgbackrest-s3" {
		t.Errorf("secretName = %q", src.secretName)
	}
	if src.repo2Path != "/pgbackrest/mgh/repo2/source-id" {
		t.Errorf("repo2Path = %q", src.repo2Path)
	}
	if src.s3Bucket != "vb-velero-backup" {
		t.Errorf("bucket = %q", src.s3Bucket)
	}
}

func Test_postgresExternalRepoFromCluster_volumeOnly(t *testing.T) {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("postgres-operator.crunchydata.com/v1beta1")
	obj.SetKind("PostgresCluster")
	obj.SetNamespace("ns")
	obj.SetName("postgres")
	if err := unstructured.SetNestedField(obj.Object, map[string]interface{}{
		"pgbackrest": map[string]interface{}{
			"repos": []interface{}{
				map[string]interface{}{
					"name": "repo1",
					"volume": map[string]interface{}{
						"volumeClaimSpec": map[string]interface{}{},
					},
				},
			},
		},
	}, "spec", "backups"); err != nil {
		t.Fatal(err)
	}
	if _, ok := postgresExternalRepoFromCluster(obj); ok {
		t.Fatal("expected no external repo")
	}
}

func Test_buildPostgresExternalBackupModifierRulesYAML(t *testing.T) {
	sources := []postgresExternalRepoSource{{
		namespace:    "multicluster-global-hub",
		name:         "postgres",
		stanza:       "db",
		secretName:   "pgbackrest-s3",
		repo2Path:    "/pgbackrest/mgh/repo2/hub-a",
		repoName:     "repo2",
		s3Bucket:     "b",
		s3Endpoint:   "e",
		s3Region:     "r",
	}}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	profileCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pgBackRestProfileConfigMapName,
			Namespace: "multicluster-global-hub",
		},
		Data: map[string]string{
			pgBackRestProfileDataKey: "[global]\nrepo2-path=/pgbackrest/mgh/repo2/hub-a\n",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(profileCM).Build()

	yamlRules, err := buildPostgresExternalBackupModifierRulesYAML(context.Background(), cl, sources)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := parseResourceModifierRulesYAML(yamlRules)
	if err != nil || len(rules) != 2 {
		t.Fatalf("rules: len=%d err=%v", len(rules), err)
	}
}

func Test_postgresClusterRestoreMergePatch_backupPathTemp(t *testing.T) {
	src := postgresExternalRepoSource{
		namespace:  "multicluster-global-hub",
		name:         "postgres",
		stanza:       "db",
		secretName:   "multicluster-global-hub-pgbackrest-s3",
		repo2Path:    "/pgbackrest/mgh/repo2/id",
		repoName:     "repo2",
		s3Bucket:     "vb-velero-backup",
		s3Endpoint:   "s3.us-east-2.amazonaws.com",
		s3Region:     "us-east-2",
	}
	raw, err := postgresClusterRestoreMergePatch(src)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	spec, _ := doc["spec"].(map[string]interface{})
	ds, _ := spec["dataSource"].(map[string]interface{})
	dsPgr, _ := ds["pgbackrest"].(map[string]interface{})
	dsGlobal, _ := dsPgr["global"].(map[string]interface{})
	if dsGlobal["repo2-path"] != "/pgbackrest/mgh/repo2/id" {
		t.Errorf("dataSource repo2-path = %v", dsGlobal["repo2-path"])
	}

	bk, _ := spec["backups"].(map[string]interface{})
	bkPgr, _ := bk["pgbackrest"].(map[string]interface{})
	bkGlobal, _ := bkPgr["global"].(map[string]interface{})
	want := "/pgbackrest/mgh/repo2/id/temp"
	if bkGlobal["repo2-path"] != want {
		t.Errorf("backups repo2-path = %v, want %s", bkGlobal["repo2-path"], want)
	}
}

func Test_rewriteProfileBackupTargetRepo2Path(t *testing.T) {
	in := "[global]\nrepo2-path=/pgbackrest/mgh/repo2/hub-a\nrepo2-retention-full=4\n"
	out, ok := rewriteProfileBackupTargetRepo2Path(in, "")
	if !ok {
		t.Fatal("expected ok")
	}
	if !strings.Contains(out, "repo2-path=/pgbackrest/mgh/repo2/hub-a/temp") {
		t.Errorf("out:\n%s", out)
	}
}

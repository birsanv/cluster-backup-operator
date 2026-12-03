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
	"testing"

	veleroapi "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func Test_setACMRestoreResourceModifier(t *testing.T) {
	veleroRestore := &veleroapi.Restore{}
	setACMRestoreResourceModifier(veleroRestore)
	if veleroRestore.Spec.ResourceModifier == nil {
		t.Fatal("expected ResourceModifier to be set")
	}
	if veleroRestore.Spec.ResourceModifier.Kind != "ConfigMap" {
		t.Errorf("Kind = %q, want ConfigMap", veleroRestore.Spec.ResourceModifier.Kind)
	}
	if veleroRestore.Spec.ResourceModifier.Name != ACMRestoreResourceModifierConfigMapName {
		t.Errorf("Name = %q, want %q", veleroRestore.Spec.ResourceModifier.Name,
			ACMRestoreResourceModifierConfigMapName)
	}
}

func Test_ensureMergedRestoreResourceModifierConfigMap_coreOnly(t *testing.T) {
	ctx := context.Background()
	ns := "open-cluster-management-backup"
	c := fake.NewClientBuilder().Build()

	if err := ensureMergedRestoreResourceModifierConfigMap(ctx, c, nil, ns, nil); err != nil {
		t.Fatalf("ensureMergedRestoreResourceModifierConfigMap: %v", err)
	}

	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, client.ObjectKey{
		Name: ACMRestoreResourceModifierConfigMapName, Namespace: ns,
	}, cm); err != nil {
		t.Fatalf("get configmap: %v", err)
	}
	if len(cm.Data) != 1 {
		t.Fatalf("expected 1 data key for Velero, got %d", len(cm.Data))
	}
	if _, ok := cm.Data[restoreResourceModifierDataKey]; !ok {
		t.Fatalf("missing key %q", restoreResourceModifierDataKey)
	}

	doc, err := parseResourceModifierRulesYAML(cm.Data[restoreResourceModifierDataKey])
	if err != nil || len(doc) != 1 {
		t.Fatalf("expected 1 core rule, got %d rules, err=%v", len(doc), err)
	}
}

func Test_buildMergedRestoreResourceModifierYAML_contributor(t *testing.T) {
	ctx := context.Background()
	ns := "open-cluster-management-backup"

	contributor := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "acm-velero-restore-modifier-custom",
			Namespace: ns,
			Annotations: map[string]string{
				BackupModifierAnnotation: "custom",
			},
		},
		Data: map[string]string{
			contributorResourceModifierDataKey: `version: v1
resourceModifierRules:
- conditions:
    groupResource: secrets
    resourceNameRegex: "^extra-"
  mergePatches:
  - patchData: '{"metadata":{"labels":{"merged":"true"}}}'
`,
		},
	}
	c := fake.NewClientBuilder().WithObjects(contributor).Build()

	merged, err := buildMergedRestoreResourceModifierYAML(ctx, c, ns)
	if err != nil {
		t.Fatalf("buildMergedRestoreResourceModifierYAML: %v", err)
	}

	rules, err := parseResourceModifierRulesYAML(merged)
	if err != nil {
		t.Fatalf("parse merged: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("expected 2 rules (core + contributor), got %d", len(rules))
	}
}

func Test_setOptionalProperties_ACMRestoreResourceModifier(t *testing.T) {
	acmRestore := createACMRestore("acm-restore", "ns").
		veleroManagedClustersBackupName("skip").
		veleroCredentialsBackupName(latestBackupStr).
		veleroResourcesBackupName(latestBackupStr).object

	for _, restype := range []ResourceType{
		Credentials, CredentialsActive, Resources, ResourcesGeneric,
		ResourcesGenericActive, ManagedClusters,
	} {
		t.Run(string(restype), func(t *testing.T) {
			veleroRestore := createRestore("velero-restore", "ns").object
			setOptionalProperties(restype, acmRestore, veleroRestore)
			if veleroRestore.Spec.ResourceModifier == nil ||
				veleroRestore.Spec.ResourceModifier.Name != ACMRestoreResourceModifierConfigMapName {
				t.Errorf("restype %s: ResourceModifier not set to aggregated CM", restype)
			}
		})
	}
}
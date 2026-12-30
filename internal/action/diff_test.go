/*
Copyright 2023 The Flux authors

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

package action

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	. "github.com/onsi/gomega"
	extjsondiff "github.com/wI2L/jsondiff"
	helmaction "helm.sh/helm/v4/pkg/action"
	helmrelease "helm.sh/helm/v4/pkg/release/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	apierrutil "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/fluxcd/pkg/apis/kustomize"
	"github.com/fluxcd/pkg/ssa"
	"github.com/fluxcd/pkg/ssa/jsondiff"
	ssanormalize "github.com/fluxcd/pkg/ssa/normalize"
	ssautil "github.com/fluxcd/pkg/ssa/utils"

	v2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/helm-controller/internal/kube"
)

func TestDiff(t *testing.T) {
	// Normally, we would create e.g. a `suite_test.go` file with a `TestMain`
	// function. As this is one of the few tests in this package which needs a
	// test cluster, we create it here instead.
	config, cleanup := newTestCluster(t)
	t.Cleanup(func() {
		t.Log("Stopping the test environment")
		if err := cleanup(); err != nil {
			t.Logf("Failed to stop the test environment: %v", err)
		}
	})

	// Construct a REST client getter for Helm's action configuration.
	getter := kube.NewMemoryRESTClientGetter(config)

	// Construct a client for to be able to mutate the cluster.
	c, err := client.New(config, client.Options{})
	if err != nil {
		t.Fatalf("Failed to create client for test environment: %v", err)
	}

	const testOwner = "helm-controller"
	const ownerToOverride = "kubectl"
	const ownerToKeep = "kube-controller-manager"

	tests := []struct {
		name          string
		manifest      string
		ignoreRules   []v2.IgnoreRule
		mutateCluster func(objs []*unstructured.Unstructured, namespace string) ([]*unstructured.Unstructured, error)
		updateCluster func(objs []*unstructured.Unstructured, namespace string) ([]*unstructured.Unstructured, client.FieldOwner, error)
		want          func(namespace string, desired, cluster []*unstructured.Unstructured) jsondiff.DiffSet
		wantErr       bool
	}{
		{
			name: "detects drift",
			manifest: `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: changed
data:
  key: value
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: deleted
data:
  key: value
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: unchanged
data:
  key: value`,
			mutateCluster: func(objs []*unstructured.Unstructured, namespace string) ([]*unstructured.Unstructured, error) {
				var clusterObjs []*unstructured.Unstructured
				for _, obj := range objs {
					if obj.GetName() == "deleted" {
						continue
					}

					obj := obj.DeepCopy()
					obj.SetNamespace(namespace)

					if obj.GetName() == "changed" {
						if err := unstructured.SetNestedField(obj.Object, "changed", "data", "key"); err != nil {
							return nil, fmt.Errorf("failed to set nested field: %w", err)
						}
					}

					clusterObjs = append(clusterObjs, obj)
				}
				return clusterObjs, nil
			},
			want: func(namespace string, desired, cluster []*unstructured.Unstructured) jsondiff.DiffSet {
				return jsondiff.DiffSet{
					{
						Type:          jsondiff.DiffTypeUpdate,
						DesiredObject: namespacedUnstructured(desired[0], namespace),
						ClusterObject: cluster[0],
						Patch: extjsondiff.Patch{
							{
								Type:     extjsondiff.OperationReplace,
								OldValue: "changed",
								Value:    "value",
								Path:     "/data/key",
							},
						},
					},
					{
						Type:          jsondiff.DiffTypeCreate,
						DesiredObject: namespacedUnstructured(desired[1], namespace),
					},
					{
						Type:          jsondiff.DiffTypeNone,
						DesiredObject: namespacedUnstructured(desired[2], namespace),
						ClusterObject: cluster[1],
					},
				}
			},
		},
		{
			name: "detects drift after kubectl edit",
			manifest: `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: changed
data:
  key: value`,
			mutateCluster: func(objs []*unstructured.Unstructured, namespace string) ([]*unstructured.Unstructured, error) {
				var clusterObjs []*unstructured.Unstructured
				for _, obj := range objs {
					obj := obj.DeepCopy()
					obj.SetNamespace(namespace)
					clusterObjs = append(clusterObjs, obj)
				}
				return clusterObjs, nil
			},
			updateCluster: func(objs []*unstructured.Unstructured, namespace string) ([]*unstructured.Unstructured, client.FieldOwner, error) {
				var clusterObjs []*unstructured.Unstructured
				for _, obj := range objs {
					obj := obj.DeepCopy()
					if err := unstructured.SetNestedField(obj.Object, "changed", "data", "anotherKey"); err != nil {
						return nil, "", fmt.Errorf("failed to set nested field: %w", err)
					}
					clusterObjs = append(clusterObjs, obj)
				}
				return clusterObjs, ownerToOverride, nil
			},
			want: func(namespace string, desired, cluster []*unstructured.Unstructured) jsondiff.DiffSet {
				return jsondiff.DiffSet{
					{
						Type:          jsondiff.DiffTypeUpdate,
						DesiredObject: namespacedUnstructured(desired[0], namespace),
						ClusterObject: cluster[0],
						Patch: extjsondiff.Patch{
							{
								Type:     extjsondiff.OperationRemove,
								Path:     "/data/anotherKey",
								OldValue: "changed",
							},
						},
					},
				}
			},
		},
		{
			name: "detect no drift if edited by kube-controller-manager",
			manifest: `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: changed
data:
  key: value`,
			mutateCluster: func(objs []*unstructured.Unstructured, namespace string) ([]*unstructured.Unstructured, error) {
				var clusterObjs []*unstructured.Unstructured
				for _, obj := range objs {
					obj := obj.DeepCopy()
					obj.SetNamespace(namespace)
					clusterObjs = append(clusterObjs, obj)
				}
				return clusterObjs, nil
			},
			updateCluster: func(objs []*unstructured.Unstructured, namespace string) ([]*unstructured.Unstructured, client.FieldOwner, error) {
				var clusterObjs []*unstructured.Unstructured
				for _, obj := range objs {
					obj := obj.DeepCopy()
					if err := unstructured.SetNestedField(obj.Object, "changed", "data", "anotherKey"); err != nil {
						return nil, "", fmt.Errorf("failed to set nested field: %w", err)
					}
					clusterObjs = append(clusterObjs, obj)
				}
				return clusterObjs, ownerToKeep, nil
			},
			want: func(namespace string, desired, cluster []*unstructured.Unstructured) jsondiff.DiffSet {
				return jsondiff.DiffSet{
					{
						Type:          jsondiff.DiffTypeNone,
						DesiredObject: namespacedUnstructured(desired[0], namespace),
						ClusterObject: cluster[0],
					},
				}
			},
		},
		{
			name:     "empty release manifest",
			manifest: "",
		},
		{
			name: "manifest with disabled annotation",
			manifest: fmt.Sprintf(`---
apiVersion: v1
kind: ConfigMap
metadata:
  name: disabled
  annotations:
    %[1]s: %[2]s
data:
  key: value`, v2.DriftDetectionMetadataKey, v2.DriftDetectionDisabledValue),
			mutateCluster: func(objs []*unstructured.Unstructured, namespace string) ([]*unstructured.Unstructured, error) {
				var clusterObjs []*unstructured.Unstructured
				for _, obj := range objs {
					obj := obj.DeepCopy()
					obj.SetNamespace(namespace)
					if err := unstructured.SetNestedField(obj.Object, "changed", "data", "key"); err != nil {
						return nil, fmt.Errorf("failed to set nested field: %w", err)
					}
					clusterObjs = append(clusterObjs, obj)
				}
				return clusterObjs, nil
			},
			want: func(namespace string, desired, cluster []*unstructured.Unstructured) jsondiff.DiffSet {
				return jsondiff.DiffSet{
					{
						Type:          jsondiff.DiffTypeExclude,
						DesiredObject: namespacedUnstructured(desired[0], namespace),
					},
				}
			},
		},
		{
			name: "adheres to ignore rules",
			manifest: `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: fully-ignored
data:
  key: value
---
apiVersion: v1
kind: Secret
metadata:
  name: partially-ignored
stringData:
  key: value
  otherKey: otherValue
---
apiVersion: v1
kind: Secret
metadata:
  name: globally-ignored
stringData:
  globalKey: globalValue
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: not-ignored
data:
  key: value`,
			mutateCluster: func(objs []*unstructured.Unstructured, namespace string) ([]*unstructured.Unstructured, error) {
				var clusterObjs []*unstructured.Unstructured
				for _, obj := range objs {
					obj := obj.DeepCopy()
					obj.SetNamespace(namespace)

					switch obj.GetName() {
					case "fully-ignored", "not-ignored":
						if err := unstructured.SetNestedField(obj.Object, "changed", "data", "key"); err != nil {
							return nil, fmt.Errorf("failed to set nested field: %w", err)
						}
					case "partially-ignored":
						if err := unstructured.SetNestedField(obj.Object, "changed", "stringData", "key"); err != nil {
							return nil, fmt.Errorf("failed to set nested field: %w", err)
						}
						if err := unstructured.SetNestedField(obj.Object, "changed", "stringData", "otherKey"); err != nil {
							return nil, fmt.Errorf("failed to set nested field: %w", err)
						}
					case "globally-ignored":
						if err := unstructured.SetNestedField(obj.Object, "changed", "stringData", "globalKey"); err != nil {
							return nil, fmt.Errorf("failed to set nested field: %w", err)
						}
					}
					clusterObjs = append(clusterObjs, obj)
				}
				return clusterObjs, nil
			},
			ignoreRules: []v2.IgnoreRule{
				{Target: &kustomize.Selector{Name: "fully-ignored"}, Paths: []string{""}},
				{Target: &kustomize.Selector{Name: "partially-ignored"}, Paths: []string{"/data/key"}},
				{Paths: []string{"/data/globalKey"}},
			},
			want: func(namespace string, desired, cluster []*unstructured.Unstructured) jsondiff.DiffSet {
				return jsondiff.DiffSet{
					{
						Type:          jsondiff.DiffTypeExclude,
						DesiredObject: namespacedUnstructured(desired[0], namespace),
					},
					{
						Type:          jsondiff.DiffTypeUpdate,
						DesiredObject: namespacedUnstructured(desired[1], namespace),
						ClusterObject: cluster[1],
						Patch: extjsondiff.Patch{
							{
								Type:     extjsondiff.OperationReplace,
								Path:     "/data/otherKey",
								OldValue: base64.StdEncoding.EncodeToString([]byte("changed")),
								Value:    base64.StdEncoding.EncodeToString([]byte("otherValue")),
							},
						},
					},
					{
						Type:          jsondiff.DiffTypeNone,
						DesiredObject: namespacedUnstructured(desired[2], namespace),
						ClusterObject: cluster[2],
					},
					{
						Type:          jsondiff.DiffTypeUpdate,
						DesiredObject: namespacedUnstructured(desired[3], namespace),
						ClusterObject: cluster[3],
						Patch: extjsondiff.Patch{
							{
								Type:     extjsondiff.OperationReplace,
								Path:     "/data/key",
								OldValue: "changed",
								Value:    "value",
							},
						},
					},
				}
			},
		},
		{
			name: "configures namespace",
			manifest: `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: without-namespace
data:
  key: value
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: with-namespace
  namespace: diff-fixed-ns
data:
  key: value`,
			mutateCluster: func(objs []*unstructured.Unstructured, namespace string) ([]*unstructured.Unstructured, error) {
				var clusterObjs []*unstructured.Unstructured

				otherNS := unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "Namespace",
					"metadata": map[string]any{
						"name": "diff-fixed-ns",
					},
				}}
				clusterObjs = append(clusterObjs, &otherNS)

				for _, obj := range objs {
					obj := obj.DeepCopy()
					if obj.GetNamespace() == "" {
						obj.SetNamespace(namespace)
					}
					clusterObjs = append(clusterObjs, obj)
				}
				return clusterObjs, nil
			},
			want: func(namespace string, desired, cluster []*unstructured.Unstructured) jsondiff.DiffSet {
				return jsondiff.DiffSet{
					{
						Type:          jsondiff.DiffTypeNone,
						DesiredObject: namespacedUnstructured(desired[0], namespace),
						ClusterObject: cluster[1],
					},
					{
						Type:          jsondiff.DiffTypeNone,
						DesiredObject: namespacedUnstructured(desired[1], desired[1].GetNamespace()),
						ClusterObject: cluster[2],
					},
				}
			},
		},
		{
			name: "configures Helm metadata",
			manifest: `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: without-helm-metadata
data:
  key: value`,
			mutateCluster: func(objs []*unstructured.Unstructured, namespace string) ([]*unstructured.Unstructured, error) {
				var clusterObjs []*unstructured.Unstructured
				for _, obj := range objs {
					obj := obj.DeepCopy()
					if obj.GetNamespace() == "" {
						obj.SetNamespace(namespace)
					}
					obj.SetAnnotations(nil)
					obj.SetLabels(nil)
					clusterObjs = append(clusterObjs, obj)
				}
				return clusterObjs, nil
			},
			want: func(namespace string, desired, cluster []*unstructured.Unstructured) jsondiff.DiffSet {
				return jsondiff.DiffSet{
					{
						Type:          jsondiff.DiffTypeUpdate,
						DesiredObject: namespacedUnstructured(desired[0], namespace),
						ClusterObject: cluster[0],
						Patch: extjsondiff.Patch{
							{
								Type: extjsondiff.OperationAdd,
								Path: "/metadata/annotations",
								Value: map[string]any{
									helmReleaseNameAnnotation:      "configures Helm metadata",
									helmReleaseNamespaceAnnotation: namespace,
								},
							},
							{
								Type: extjsondiff.OperationAdd,
								Path: "/metadata/labels",
								Value: map[string]any{
									appManagedByLabel: appManagedByHelm,
								},
							},
						},
					},
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)

			ns, err := generateNamespace(ctx, c, "diff-action")
			if err != nil {
				t.Fatalf("Failed to generate namespace: %v", err)
			}
			t.Cleanup(func() {
				if err := c.Delete(context.Background(), ns); client.IgnoreNotFound(err) != nil {
					t.Logf("Failed to delete generated namespace: %v", err)
				}
			})

			rls := &helmrelease.Release{Name: tt.name, Namespace: ns.Name, Manifest: tt.manifest}

			objs, err := ssautil.ReadObjects(strings.NewReader(tt.manifest))
			if err != nil {
				t.Fatalf("Failed to read release objects: %v", err)
			}
			for _, obj := range objs {
				setHelmMetadata(obj, rls)
			}

			clusterObjs := objs
			if tt.mutateCluster != nil {
				if clusterObjs, err = tt.mutateCluster(objs, ns.Name); err != nil {
					t.Fatalf("Failed to modify cluster resource: %v", err)
				}
			}

			t.Cleanup(func() {
				for _, obj := range clusterObjs {
					if err := c.Delete(context.Background(), obj); client.IgnoreNotFound(err) != nil {
						t.Logf("Failed to delete object: %v", err)
					}
				}
			})

			for _, obj := range clusterObjs {
				if err = ssanormalize.Unstructured(obj); err != nil {
					t.Fatalf("Failed to normalize cluster manifest: %v", err)
				}
				if err := c.Create(ctx, obj, client.FieldOwner(testOwner)); err != nil {
					t.Fatalf("Failed to create object: %v", err)
				}
			}

			if tt.updateCluster != nil {
				// tt.updateCluster emulates out-of-band modifications like `kubectl edit`
				var (
					fieldOwner client.FieldOwner
				)
				if clusterObjs, fieldOwner, err = tt.updateCluster(clusterObjs, ns.Name); err != nil {
					t.Fatalf("Failed to modify cluster resource: %v", err)
				}
				for _, obj := range clusterObjs {
					if err := c.Update(ctx, obj, fieldOwner); err != nil {
						t.Fatalf("Failed to update object: %v", err)
					}
				}
			}

			got, err := Diff(ctx, &helmaction.Configuration{RESTClientGetter: getter}, rls, testOwner, []string{ownerToOverride}, tt.ignoreRules...)
			if (err != nil) != tt.wantErr {
				t.Errorf("Diff() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			// Refresh all objects since Diff might do mutations and this would change resourceVersion
			for _, obj := range clusterObjs {
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
					t.Fatalf("Failed to create object: %v", err)
				}
			}

			var want jsondiff.DiffSet
			if tt.want != nil {
				want = tt.want(ns.Name, objs, clusterObjs)
			}
			if diff := cmp.Diff(want, got, cmpopts.IgnoreUnexported(extjsondiff.Operation{})); diff != "" {
				t.Errorf("Diff() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestApplyDiff(t *testing.T) {
	// Normally, we would create e.g. a `suite_test.go` file with a `TestMain`
	// function. As this is one of the few tests in this package which needs a
	// test cluster, we create it here instead.
	config, cleanup := newTestCluster(t)
	t.Cleanup(func() {
		t.Log("Stopping the test environment")
		if err := cleanup(); err != nil {
			t.Logf("Failed to stop the test environment: %v", err)
		}
	})

	// Construct a REST client getter for Helm's action configuration.
	getter := kube.NewMemoryRESTClientGetter(config)

	// Construct a client for to be able to mutate the cluster.
	c, err := client.New(config, client.Options{})
	if err != nil {
		t.Fatalf("Failed to create client for test environment: %v", err)
	}

	const testOwner = "helm-controller"

	tests := []struct {
		name    string
		diffSet func(namespace string) jsondiff.DiffSet
		expect  func(g *GomegaWithT, namespace string, got *ssa.ChangeSet, err error)
	}{
		{
			name: "creates and updates resources",
			diffSet: func(namespace string) jsondiff.DiffSet {
				return jsondiff.DiffSet{
					{
						Type: jsondiff.DiffTypeCreate,
						DesiredObject: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "v1",
								"kind":       "Secret",
								"metadata": map[string]any{
									"name":      "test-secret",
									"namespace": namespace,
								},
								"stringData": map[string]any{
									"key": "value",
								},
							},
						},
					},
					{
						Type: jsondiff.DiffTypeUpdate,
						DesiredObject: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "v1",
								"kind":       "ConfigMap",
								"metadata": map[string]any{
									"name":      "test-cm",
									"namespace": namespace,
								},
								"data": map[string]any{
									"key": "value",
								},
							},
						},
						ClusterObject: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "v1",
								"kind":       "ConfigMap",
								"metadata": map[string]any{
									"name":      "test-cm",
									"namespace": namespace,
								},
								"data": map[string]any{
									"key": "changed",
								},
							},
						},
						Patch: extjsondiff.Patch{
							{
								Type:  extjsondiff.OperationReplace,
								Path:  "/data/key",
								Value: "value",
							},
						},
					},
				}
			},
			expect: func(g *GomegaWithT, namespace string, got *ssa.ChangeSet, err error) {
				g.THelper()

				g.Expect(err).NotTo(HaveOccurred())

				g.Expect(got).NotTo(BeNil())
				g.Expect(got.Entries).To(HaveLen(2))

				g.Expect(got.Entries[0].Subject).To(Equal("Secret/" + namespace + "/test-secret"))
				g.Expect(got.Entries[0].Action).To(Equal(ssa.CreatedAction))
				g.Expect(c.Get(context.TODO(), types.NamespacedName{
					Namespace: namespace,
					Name:      "test-secret",
				}, &corev1.Secret{})).To(Succeed())

				g.Expect(got.Entries[1].Subject).To(Equal("ConfigMap/" + namespace + "/test-cm"))
				g.Expect(got.Entries[1].Action).To(Equal(ssa.ConfiguredAction))
				cm := &corev1.ConfigMap{}
				g.Expect(c.Get(context.TODO(), types.NamespacedName{
					Namespace: namespace,
					Name:      "test-cm",
				}, cm)).To(Succeed())
				g.Expect(cm.Data).To(HaveKeyWithValue("key", "value"))
			},
		},
		{
			name: "continues on error",
			diffSet: func(namespace string) jsondiff.DiffSet {
				return jsondiff.DiffSet{
					{
						Type: jsondiff.DiffTypeCreate,
						DesiredObject: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "v1",
								"kind":       "Secret",
								"metadata": map[string]any{
									"name":      "invalid-test-secret",
									"namespace": namespace,
								},
								"data": map[string]any{
									// Illegal base64 encoded data.
									"key": "secret value",
								},
							},
						},
					},
					{
						Type: jsondiff.DiffTypeCreate,
						DesiredObject: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "v1",
								"kind":       "ConfigMap",
								"metadata": map[string]any{
									"name":      "test-cm",
									"namespace": namespace,
								},
							},
						},
					},
					{
						Type: jsondiff.DiffTypeUpdate,
						DesiredObject: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "v1",
								"kind":       "Secret",
								"metadata": map[string]any{
									"name":      "invalid-test-secret-update",
									"namespace": namespace,
								},
								"data": map[string]any{
									// Illegal base64 encoded data.
									"key": "secret value2",
								},
							},
						},
						ClusterObject: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "v1",
								"kind":       "Secret",
								"metadata": map[string]any{
									"name":      "invalid-test-secret-update",
									"namespace": namespace,
								},
								"stringData": map[string]any{
									"key": "value",
								},
							},
						},
						Patch: extjsondiff.Patch{
							{
								Type: extjsondiff.OperationReplace,
								Path: "/data/key",
								// Illegal base64 encoded data.
								Value: "value",
							},
						},
					},
					{
						Type: jsondiff.DiffTypeUpdate,
						DesiredObject: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "v1",
								"kind":       "ConfigMap",
								"metadata": map[string]any{
									"name":      "test-cm-2",
									"namespace": namespace,
								},
								"data": map[string]any{
									"key": "value",
								},
							},
						},
						ClusterObject: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "v1",
								"kind":       "ConfigMap",
								"metadata": map[string]any{
									"name":      "test-cm-2",
									"namespace": namespace,
								},
								"data": map[string]any{
									"key": "changed",
								},
							},
						},
						Patch: extjsondiff.Patch{
							{
								Type:  extjsondiff.OperationReplace,
								Path:  "/data/key",
								Value: "value",
							},
						},
					},
				}
			},
			expect: func(g *GomegaWithT, namespace string, got *ssa.ChangeSet, err error) {
				g.THelper()

				g.Expect(err).To(HaveOccurred())
				g.Expect(err.(apierrutil.Aggregate).Errors()).To(HaveLen(2))
				g.Expect(err.Error()).To(ContainSubstring("invalid-test-secret creation failure"))
				g.Expect(err.Error()).To(ContainSubstring("invalid-test-secret-update patch failure"))

				// Verify that the error message does not contain the secret data.
				g.Expect(err.Error()).ToNot(ContainSubstring("secret value"))
				g.Expect(err.Error()).ToNot(ContainSubstring("secret value2"))

				g.Expect(got).NotTo(BeNil())
				g.Expect(got.Entries).To(HaveLen(2))

				g.Expect(got.Entries[0].Subject).To(Equal("ConfigMap/" + namespace + "/test-cm"))
				g.Expect(got.Entries[0].Action).To(Equal(ssa.CreatedAction))
				g.Expect(c.Get(context.TODO(), types.NamespacedName{
					Namespace: namespace,
					Name:      "test-cm",
				}, &corev1.ConfigMap{})).To(Succeed())

				g.Expect(got.Entries[1].Subject).To(Equal("ConfigMap/" + namespace + "/test-cm-2"))
				g.Expect(got.Entries[1].Action).To(Equal(ssa.ConfiguredAction))

				cm2 := &corev1.ConfigMap{}
				g.Expect(c.Get(context.TODO(), types.NamespacedName{
					Namespace: namespace,
					Name:      "test-cm-2",
				}, cm2)).To(Succeed())
				g.Expect(cm2.Data).To(HaveKeyWithValue("key", "value"))
			},
		},
		{
			name: "creates namespace before dependent resources",
			diffSet: func(namespace string) jsondiff.DiffSet {
				otherNS := generateName("test-ns")

				return jsondiff.DiffSet{
					{
						Type: jsondiff.DiffTypeCreate,
						DesiredObject: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "v1",
								"kind":       "ConfigMap",
								"metadata": map[string]any{
									"name":      "test-cm",
									"namespace": otherNS,
								},
							},
						},
					},
					{
						Type: jsondiff.DiffTypeCreate,
						DesiredObject: &unstructured.Unstructured{
							Object: map[string]any{
								"apiVersion": "v1",
								"kind":       "Namespace",
								"metadata": map[string]any{
									"name": otherNS,
								},
							},
						},
					},
				}
			},
			expect: func(g *GomegaWithT, namespace string, got *ssa.ChangeSet, err error) {
				g.THelper()

				g.Expect(err).NotTo(HaveOccurred())

				g.Expect(got).NotTo(BeNil())
				g.Expect(got.Entries).To(HaveLen(2))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)

			ns, err := generateNamespace(ctx, c, "diff-action")
			if err != nil {
				t.Fatalf("Failed to generate namespace: %v", err)
			}
			t.Cleanup(func() {
				if err := c.Delete(context.Background(), ns); client.IgnoreNotFound(err) != nil {
					t.Logf("Failed to delete generated namespace: %v", err)
				}
			})

			diff := tt.diffSet(ns.Name)

			for _, d := range diff {
				if d.ClusterObject != nil {
					if err := c.Create(ctx, d.ClusterObject, client.FieldOwner(testOwner)); err != nil {
						t.Fatalf("Failed to create cluster object: %v", err)
					}
					t.Cleanup(func() {
						if err := c.Delete(ctx, d.ClusterObject); client.IgnoreNotFound(err) != nil {
							t.Logf("Failed to delete cluster object: %v", err)
						}
					})
				}
			}

			got, err := ApplyDiff(context.Background(), &helmaction.Configuration{RESTClientGetter: getter}, diff, testOwner)
			tt.expect(g, ns.Name, got, err)
		})
	}
}

// newTestCluster creates a new test cluster and returns a rest.Config and a
// function to stop the test cluster.
func newTestCluster(t *testing.T) (*rest.Config, func() error) {
	t.Helper()

	testEnv := &envtest.Environment{}

	t.Log("Starting the test environment")
	if _, err := testEnv.Start(); err != nil {
		t.Fatalf("Failed to start the test environment: %v", err)
	}

	return testEnv.Config, testEnv.Stop
}

// generateNamespace creates a new namespace with the given generateName and
// returns the namespace object.
func generateNamespace(ctx context.Context, c client.Client, generateName string) (*corev1.Namespace, error) {
	ns := &corev1.Namespace{
		GenerateName: fmt.Sprintf("%s-", generateName),
	}
	if err := c.Create(ctx, ns); err != nil {
		return nil, err
	}
	return ns, nil
}

// generateName generates a name with the given name and a random suffix.
func generateName(name string) string {
	return fmt.Sprintf("%s-%s", name, rand.String(5))
}

func namespacedUnstructured(obj *unstructured.Unstructured, namespace string) *unstructured.Unstructured {
	obj = obj.DeepCopy()
	obj.SetNamespace(namespace)
	_ = ssanormalize.Unstructured(obj)
	return obj
}

func TestDiffObjects_IgnorePathsDryRun(t *testing.T) {
	const testOwner = "helm-controller"

	newConfigMap := func(name, namespace string, data map[string]any, rv string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]any{
					"name":      name,
					"namespace": namespace,
				},
				"data": data,
			},
		}
		if rv != "" {
			obj.SetResourceVersion(rv)
		}
		return obj
	}

	// simulateDryRunPatch mimics a Kubernetes API server SSA dry-run Patch,
	// optionally running a validating webhook check on the submitted object.
	newDryRunClient := func(liveObjs []*unstructured.Unstructured, validate func(submitted *unstructured.Unstructured) error, recorded *[]*unstructured.Unstructured) client.Client {
		builder := fake.NewClientBuilder()
		for _, o := range liveObjs {
			builder = builder.WithObjects(o.DeepCopy())
		}
		return builder.WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				u := obj.(*unstructured.Unstructured)
				if recorded != nil {
					*recorded = append(*recorded, u.DeepCopy())
				}
				if validate != nil {
					if err := validate(u); err != nil {
						return err
					}
				}
				existing := &unstructured.Unstructured{}
				existing.SetGroupVersionKind(u.GroupVersionKind())
				if err := c.Get(ctx, client.ObjectKeyFromObject(u), existing); err != nil {
					if apierrors.IsNotFound(err) {
						return nil
					}
					return err
				}
				u.SetResourceVersion(existing.GetResourceVersion())
				return nil
			},
		}).Build()
	}

	t.Run("keeps live value for ignored path in dry-run and avoids webhook rejection", func(t *testing.T) {
		g := NewWithT(t)

		live := newConfigMap("cluster-cfg", "default", map[string]any{
			"size":  "10Gi",
			"other": "old",
		}, "1")
		desired := newConfigMap("cluster-cfg", "default", map[string]any{
			"size":  "5Gi",
			"other": "new",
		}, "")

		var recorded []*unstructured.Unstructured
		c := newDryRunClient(
			[]*unstructured.Unstructured{live},
			func(submitted *unstructured.Unstructured) error {
				size, _, _ := unstructured.NestedString(submitted.Object, "data", "size")
				if size == "5Gi" {
					return apierrors.NewInvalid(
						schema.GroupKind{Kind: "ConfigMap"},
						submitted.GetName(),
						field.ErrorList{field.Invalid(field.NewPath("data", "size"), size, "shrinking size is forbidden")},
					)
				}
				return nil
			},
			&recorded,
		)

		rules := jsondiff.IgnoreRules{{Paths: []string{"/data/size"}}}
		set, err := diffObjects(context.Background(), c, []*unstructured.Unstructured{desired}, testOwner, rules)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(set).To(HaveLen(1))
		g.Expect(set[0].Type).To(Equal(jsondiff.DiffTypeUpdate))
		wantPatch := extjsondiff.Patch{
			{
				Type:     extjsondiff.OperationReplace,
				Path:     "/data/other",
				OldValue: "old",
				Value:    "new",
			},
		}
		if diff := cmp.Diff(wantPatch, set[0].Patch, cmpopts.IgnoreUnexported(extjsondiff.Operation{})); diff != "" {
			t.Fatalf("Patch mismatch (-want +got):\n%s", diff)
		}

		// Original desired object must remain untouched.
		desiredObj := set[0].DesiredObject.(*unstructured.Unstructured)
		desiredSize, _, _ := unstructured.NestedString(desiredObj.Object, "data", "size")
		g.Expect(desiredSize).To(Equal("5Gi"))

		// Object sent to dry-run Patch must carry the live value.
		g.Expect(recorded).To(HaveLen(1))
		submittedSize, _, _ := unstructured.NestedString(recorded[0].Object, "data", "size")
		g.Expect(submittedSize).To(Equal("10Gi"))
	})

	t.Run("removes ignored path absent from live object", func(t *testing.T) {
		g := NewWithT(t)

		live := newConfigMap("cluster-cfg", "default", map[string]any{
			"other": "old",
		}, "1")
		desired := newConfigMap("cluster-cfg", "default", map[string]any{
			"extra": "disallowed",
			"other": "new",
		}, "")

		var recorded []*unstructured.Unstructured
		c := newDryRunClient([]*unstructured.Unstructured{live}, nil, &recorded)

		rules := jsondiff.IgnoreRules{{Paths: []string{"/data/extra"}}}
		set, err := diffObjects(context.Background(), c, []*unstructured.Unstructured{desired}, testOwner, rules)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(set).To(HaveLen(1))
		g.Expect(set[0].Type).To(Equal(jsondiff.DiffTypeUpdate))
		g.Expect(recorded).To(HaveLen(1))
		_, found, _ := unstructured.NestedString(recorded[0].Object, "data", "extra")
		g.Expect(found).To(BeFalse())
	})

	t.Run("adopts ignored path present in live object when absent from desired", func(t *testing.T) {
		g := NewWithT(t)

		live := newConfigMap("cluster-cfg", "default", map[string]any{
			"liveOnly": "keep",
			"other":    "same",
		}, "1")
		desired := newConfigMap("cluster-cfg", "default", map[string]any{
			"other": "same",
		}, "")

		var recorded []*unstructured.Unstructured
		c := newDryRunClient([]*unstructured.Unstructured{live}, nil, &recorded)

		rules := jsondiff.IgnoreRules{{Paths: []string{"/data/liveOnly"}}}
		set, err := diffObjects(context.Background(), c, []*unstructured.Unstructured{desired}, testOwner, rules)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(set).To(HaveLen(1))
		g.Expect(set[0].Type).To(Equal(jsondiff.DiffTypeNone))
		g.Expect(recorded).To(HaveLen(1))
		val, found, _ := unstructured.NestedString(recorded[0].Object, "data", "liveOnly")
		g.Expect(found).To(BeTrue())
		g.Expect(val).To(Equal("keep"))
	})

	t.Run("leaves non-existent resource untouched for dry-run", func(t *testing.T) {
		g := NewWithT(t)

		desired := newConfigMap("new-cfg", "default", map[string]any{
			"size": "5Gi",
		}, "")

		var recorded []*unstructured.Unstructured
		c := newDryRunClient(nil, nil, &recorded)

		rules := jsondiff.IgnoreRules{{Paths: []string{"/data/size"}}}
		set, err := diffObjects(context.Background(), c, []*unstructured.Unstructured{desired}, testOwner, rules)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(set).To(HaveLen(1))
		g.Expect(set[0].Type).To(Equal(jsondiff.DiffTypeCreate))
		g.Expect(recorded).To(HaveLen(1))
		val, _, _ := unstructured.NestedString(recorded[0].Object, "data", "size")
		g.Expect(val).To(Equal("5Gi"))
	})

	t.Run("IgnorePathRoot skips dry-run", func(t *testing.T) {
		g := NewWithT(t)

		desired := newConfigMap("ignored-cfg", "default", map[string]any{"size": "5Gi"}, "")
		var recorded []*unstructured.Unstructured
		c := newDryRunClient(nil, nil, &recorded)

		rules := jsondiff.IgnoreRules{{Paths: []string{jsondiff.IgnorePathRoot}}}
		set, err := diffObjects(context.Background(), c, []*unstructured.Unstructured{desired}, testOwner, rules)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(set).To(HaveLen(1))
		g.Expect(set[0].Type).To(Equal(jsondiff.DiffTypeExclude))
		g.Expect(recorded).To(BeEmpty())
	})

	t.Run("selector scopes dry-run live-value alignment", func(t *testing.T) {
		g := NewWithT(t)

		liveA := newConfigMap("cm-a", "default", map[string]any{"size": "10Gi"}, "1")
		liveB := newConfigMap("cm-b", "default", map[string]any{"size": "10Gi"}, "1")
		desiredA := newConfigMap("cm-a", "default", map[string]any{"size": "5Gi"}, "")
		desiredB := newConfigMap("cm-b", "default", map[string]any{"size": "5Gi"}, "")

		var recorded []*unstructured.Unstructured
		c := newDryRunClient([]*unstructured.Unstructured{liveA, liveB}, nil, &recorded)

		rules := jsondiff.IgnoreRules{{
			Selector: &jsondiff.Selector{Name: "cm-a"},
			Paths:    []string{"/data/size"},
		}}
		set, err := diffObjects(context.Background(), c, []*unstructured.Unstructured{desiredA, desiredB}, testOwner, rules)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(set).To(HaveLen(2))
		g.Expect(set[0].Type).To(Equal(jsondiff.DiffTypeNone))
		g.Expect(set[1].Type).To(Equal(jsondiff.DiffTypeUpdate))

		g.Expect(recorded).To(HaveLen(2))
		sizeA, _, _ := unstructured.NestedString(recorded[0].Object, "data", "size")
		sizeB, _, _ := unstructured.NestedString(recorded[1].Object, "data", "size")
		g.Expect(sizeA).To(Equal("10Gi"))
		g.Expect(sizeB).To(Equal("5Gi"))
	})

	t.Run("returns error on invalid JSON pointer while preserving graceful diffs", func(t *testing.T) {
		g := NewWithT(t)

		liveBad := newConfigMap("bad-cfg", "default", map[string]any{"size": "10Gi"}, "1")
		liveGood := newConfigMap("good-cfg", "default", map[string]any{"other": "old"}, "1")
		desiredBad := newConfigMap("bad-cfg", "default", map[string]any{"size": "5Gi"}, "")
		desiredGood := newConfigMap("good-cfg", "default", map[string]any{"other": "new"}, "")

		c := newDryRunClient([]*unstructured.Unstructured{liveBad, liveGood}, nil, nil)

		rules := jsondiff.IgnoreRules{{
			Selector: &jsondiff.Selector{Name: "bad-cfg"},
			Paths:    []string{"invalid-pointer"},
		}}
		set, err := diffObjects(context.Background(), c, []*unstructured.Unstructured{desiredBad, desiredGood}, testOwner, rules)
		g.Expect(err).To(HaveOccurred())
		g.Expect(set).To(HaveLen(1))
		g.Expect(set[0].GetName()).To(Equal("good-cfg"))
		g.Expect(set[0].Type).To(Equal(jsondiff.DiffTypeUpdate))
	})

	t.Run("removes multiple array indices without index-shift corruption", func(t *testing.T) {
		g := NewWithT(t)

		live := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]any{
					"name":            "array-cfg",
					"namespace":       "default",
					"resourceVersion": "1",
				},
				"spec": map[string]any{
					"containers": []any{},
				},
			},
		}
		desired := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]any{
					"name":      "array-cfg",
					"namespace": "default",
				},
				"spec": map[string]any{
					"containers": []any{
						map[string]any{"name": "c0"},
						map[string]any{"name": "c1"},
						map[string]any{"name": "c2"},
					},
				},
			},
		}

		var recorded []*unstructured.Unstructured
		c := newDryRunClient([]*unstructured.Unstructured{live}, nil, &recorded)

		rules := jsondiff.IgnoreRules{{Paths: []string{"/spec/containers/0", "/spec/containers/1"}}}
		_, err := diffObjects(context.Background(), c, []*unstructured.Unstructured{desired}, testOwner, rules)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(recorded).To(HaveLen(1))
		containers, found, _ := unstructured.NestedSlice(recorded[0].Object, "spec", "containers")
		g.Expect(found).To(BeTrue())
		g.Expect(containers).To(Equal([]any{map[string]any{"name": "c2"}}))
	})

	t.Run("aligns Secret stringData when ignore rule targets /data/<key>", func(t *testing.T) {
		g := NewWithT(t)

		liveSecret := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata": map[string]any{
					"name":            "app-secret",
					"namespace":       "default",
					"resourceVersion": "1",
				},
				"data": map[string]any{
					"ignored": "bGl2ZQ==",
					"other":   "b2xk",
				},
			},
		}
		desiredSecret := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata": map[string]any{
					"name":      "app-secret",
					"namespace": "default",
				},
				"stringData": map[string]any{
					"ignored": "disallowed",
					"other":   "new",
				},
			},
		}

		var recorded []*unstructured.Unstructured
		c := newDryRunClient(
			[]*unstructured.Unstructured{liveSecret},
			func(submitted *unstructured.Unstructured) error {
				if _, has, _ := unstructured.NestedString(submitted.Object, "stringData", "ignored"); has {
					return apierrors.NewInvalid(
						schema.GroupKind{Kind: "Secret"},
						submitted.GetName(),
						field.ErrorList{field.Invalid(field.NewPath("stringData", "ignored"), "disallowed", "cannot overwrite ignored secret key")},
					)
				}
				return nil
			},
			&recorded,
		)

		rules := jsondiff.IgnoreRules{{Paths: []string{"/data/ignored"}}}
		_, err := diffObjects(context.Background(), c, []*unstructured.Unstructured{desiredSecret}, testOwner, rules)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(recorded).To(HaveLen(1))
		val, found, _ := unstructured.NestedString(recorded[0].Object, "data", "ignored")
		g.Expect(found).To(BeTrue())
		g.Expect(val).To(Equal("bGl2ZQ=="))
		_, hasStringDataIgnored, _ := unstructured.NestedString(recorded[0].Object, "stringData", "ignored")
		g.Expect(hasStringDataIgnored).To(BeFalse())
	})
}

func BenchmarkDiffObjects_IgnorePathsDryRun(b *testing.B) {
	live := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":            "bench-cfg",
				"namespace":       "default",
				"resourceVersion": "1",
			},
			"data": map[string]any{
				"size":  "10Gi",
				"other": "old",
			},
		},
	}
	desired := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "bench-cfg",
				"namespace": "default",
			},
			"data": map[string]any{
				"size":  "5Gi",
				"other": "new",
			},
		},
	}

	c := fake.NewClientBuilder().
		WithObjects(live.DeepCopy()).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				u := obj.(*unstructured.Unstructured)
				u.SetResourceVersion("1")
				return nil
			},
		}).
		Build()

	rules := jsondiff.IgnoreRules{{Paths: []string{"/data/size"}}}
	objects := []*unstructured.Unstructured{desired}
	ctx := context.Background()

	b.Run("with_ignore_rules", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := diffObjects(ctx, c, objects, "helm-controller", rules); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("without_ignore_rules", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := diffObjects(ctx, c, objects, "helm-controller", nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}

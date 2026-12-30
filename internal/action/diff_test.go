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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	apierrutil "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
				// Ignored fields adopt their live values in the desired
				// object, so the dry-run submits what is already running.
				partiallyIgnored := namespacedUnstructured(desired[1], namespace)
				_ = unstructured.SetNestedField(partiallyIgnored.Object,
					base64.StdEncoding.EncodeToString([]byte("changed")), "data", "key")
				globallyIgnored := namespacedUnstructured(desired[2], namespace)
				_ = unstructured.SetNestedField(globallyIgnored.Object,
					base64.StdEncoding.EncodeToString([]byte("changed")), "data", "globalKey")
				return jsondiff.DiffSet{
					{
						Type:          jsondiff.DiffTypeExclude,
						DesiredObject: namespacedUnstructured(desired[0], namespace),
					},
					{
						Type:          jsondiff.DiffTypeUpdate,
						DesiredObject: partiallyIgnored,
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
						DesiredObject: globallyIgnored,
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

// TestDiff_IgnoredFieldDryRun verifies that fields covered by drift
// detection ignore rules keep their live values in the object sent for
// the server-side dry-run. The Widget CRD rejects size shrinks through a
// CEL transition rule, standing in for a validating webhook: the chart
// declares a smaller size than the live object, and the dry-run must not
// be rejected for a field the user told us to ignore.
func TestDiff_IgnoredFieldDryRun(t *testing.T) {
	g := NewWithT(t)
	config, cleanup := newTestCluster(t)
	t.Cleanup(func() {
		if err := cleanup(); err != nil {
			t.Logf("Failed to stop the test environment: %v", err)
		}
	})
	getter := kube.NewMemoryRESTClientGetter(config)
	c, err := client.New(config, client.Options{})
	g.Expect(err).NotTo(HaveOccurred())

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	crd := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": "widgets.example.com"},
		"spec": map[string]any{
			"group": "example.com",
			"names": map[string]any{
				"kind":     "Widget",
				"listKind": "WidgetList",
				"plural":   "widgets",
				"singular": "widget",
			},
			"scope": "Namespaced",
			"versions": []any{
				map[string]any{
					"name":    "v1",
					"served":  true,
					"storage": true,
					"schema": map[string]any{
						"openAPIV3Schema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"spec": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"size": map[string]any{"type": "integer"},
									},
									"x-kubernetes-validations": []any{
										map[string]any{
											"rule":    "self.size >= oldSelf.size",
											"message": "size cannot shrink",
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}}
	g.Expect(c.Create(ctx, crd)).To(Succeed())
	g.Eventually(func() bool {
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(crd.GroupVersionKind())
		if err := c.Get(ctx, client.ObjectKeyFromObject(crd), got); err != nil {
			return false
		}
		conditions, found, err := unstructured.NestedSlice(got.Object, "status", "conditions")
		if err != nil || !found {
			return false
		}
		for _, condition := range conditions {
			cond, ok := condition.(map[string]any)
			if ok && cond["type"] == "Established" && cond["status"] == "True" {
				return true
			}
		}
		return false
	}, time.Minute, time.Second).Should(BeTrue())

	ns, err := generateNamespace(ctx, c, "diff-ignore")
	g.Expect(err).NotTo(HaveOccurred())

	// Live object: size was raised in-cluster after install.
	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "example.com/v1",
		"kind":       "Widget",
		"metadata": map[string]any{
			"name":      "widget",
			"namespace": ns.Name,
			"labels":    map[string]any{appManagedByLabel: appManagedByHelm},
			"annotations": map[string]any{
				helmReleaseNameAnnotation:      "ignored-field",
				helmReleaseNamespaceAnnotation: ns.Name,
			},
		},
		"spec": map[string]any{"size": int64(20)},
	}}
	g.Expect(c.Create(ctx, live, client.FieldOwner("helm-controller"))).To(Succeed())

	// Chart manifest still declares the smaller size.
	manifest := `---
apiVersion: example.com/v1
kind: Widget
metadata:
  name: widget
spec:
  size: 10`
	rls := &helmrelease.Release{Name: "ignored-field", Namespace: ns.Name, Manifest: manifest}

	set, err := Diff(ctx, &helmaction.Configuration{RESTClientGetter: getter}, rls,
		"helm-controller", nil, v2.IgnoreRule{Paths: []string{"/spec/size"}})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(set).To(HaveLen(1))
	g.Expect(set[0].Type).To(Equal(jsondiff.DiffTypeNone))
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

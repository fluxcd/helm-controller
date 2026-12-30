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
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	helmaction "helm.sh/helm/v4/pkg/action"
	helmrelease "helm.sh/helm/v4/pkg/release/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	apierrutil "k8s.io/apimachinery/pkg/util/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/fluxcd/cli-utils/pkg/object"
	"github.com/fluxcd/pkg/ssa"
	"github.com/fluxcd/pkg/ssa/jsondiff"
	ssanormalize "github.com/fluxcd/pkg/ssa/normalize"
	ssautil "github.com/fluxcd/pkg/ssa/utils"

	v2 "github.com/fluxcd/helm-controller/api/v2"

	"github.com/fluxcd/helm-controller/internal/diff"
)

// Diff returns a jsondiff.DiffSet of the changes between the state of the
// cluster and the Helm release.Release manifest.
func Diff(ctx context.Context, config *helmaction.Configuration, rls *helmrelease.Release, fieldOwner string, disallowedFieldManagers []string, ignore ...v2.IgnoreRule) (jsondiff.DiffSet, error) {
	// Create a dry-run only client to use solely for diffing.
	cfg, err := config.RESTClientGetter.ToRESTConfig()
	if err != nil {
		return nil, err
	}
	c, err := client.New(cfg, client.Options{DryRun: new(true)})
	if err != nil {
		return nil, err
	}

	// Read the release manifest and normalize the objects.
	objects, err := ssautil.ReadObjects(strings.NewReader(rls.Manifest))
	if err != nil {
		return nil, fmt.Errorf("failed to read objects from release manifest: %w", err)
	}
	if err = ssanormalize.UnstructuredListWithScheme(objects, c.Scheme()); err != nil {
		return nil, fmt.Errorf("failed to normalize release objects: %w", err)
	}

	var (
		isNamespacedGVK = map[string]bool{}
		errs            []error
	)
	for _, obj := range objects {
		// Set the Helm metadata on the object which is normally set by Helm
		// during object creation.
		setHelmMetadata(obj, rls)

		// Set the namespace of the object if it is not set.
		if obj.GetNamespace() == "" {
			// Manifest does not contain the namespace of the release.
			// Figure out if the object is namespaced if the namespace is not
			// explicitly set, and configure the namespace accordingly.
			objGVK := obj.GetObjectKind().GroupVersionKind().String()
			if _, ok := isNamespacedGVK[objGVK]; !ok {
				namespaced, err := apiutil.IsObjectNamespaced(obj, c.Scheme(), c.RESTMapper())
				if err != nil {
					errs = append(errs, fmt.Errorf("failed to determine if %s is namespace scoped: %w",
						obj.GetObjectKind().GroupVersionKind().Kind, err))
					continue
				}
				// Cache the result, so we don't have to do this for every object
				isNamespacedGVK[objGVK] = namespaced
			}
			if isNamespacedGVK[objGVK] {
				obj.SetNamespace(rls.Namespace)
			}
		}
	}

	if len(disallowedFieldManagers) > 0 {
		c, err := client.New(cfg, client.Options{})
		if err != nil {
			return nil, err
		}
		for _, obj := range objects {
			err = replaceDisallowedFieldManagers(ctx, c, fieldOwner, disallowedFieldManagers, obj)
			if err != nil {
				return nil, fmt.Errorf("failed to clean-up disallowed field managers: %w", err)
			}
		}
	}

	// Add ignore rules to the diffing configuration.
	var ignoreRules jsondiff.IgnoreRules
	for _, rule := range ignore {
		r := jsondiff.IgnoreRule{
			Paths: rule.Paths,
		}
		if rule.Target != nil {
			r.Selector = &jsondiff.Selector{
				Group:              rule.Target.Group,
				Version:            rule.Target.Version,
				Kind:               rule.Target.Kind,
				Name:               rule.Target.Name,
				Namespace:          rule.Target.Namespace,
				AnnotationSelector: rule.Target.AnnotationSelector,
				LabelSelector:      rule.Target.LabelSelector,
			}
		}
		ignoreRules = append(ignoreRules, r)
	}

	// Actually diff the objects.
	set, err := diffObjects(ctx, c, objects, fieldOwner, ignoreRules)
	if err != nil {
		errs = append(errs, err)
	}
	return set, apierrutil.Reduce(apierrutil.Flatten(apierrutil.NewAggregate(errs)))
}

// diffObjects runs jsondiff.UnstructuredList for the given objects, ensuring
// that any ignored paths keep their live cluster values in the objects sent
// for the server-side dry-run so ignored fields cannot trigger admission
// rejections.
func diffObjects(
	ctx context.Context,
	c client.Client,
	objects []*unstructured.Unstructured,
	fieldOwner string,
	ignoreRules jsondiff.IgnoreRules,
) (jsondiff.DiffSet, error) {
	diffOpts := []jsondiff.ListOption{
		jsondiff.FieldOwner(fieldOwner),
		jsondiff.ExclusionSelector{v2.DriftDetectionMetadataKey: v2.DriftDetectionDisabledValue},
		jsondiff.Rationalize(true),
		jsondiff.Graceful(true),
	}

	dryRunObjects := objects
	var origByDryRun map[*unstructured.Unstructured]*unstructured.Unstructured
	var errs []error
	if len(ignoreRules) > 0 {
		diffOpts = append(diffOpts, ignoreRules)

		var prepErrs []error
		var err error
		dryRunObjects, origByDryRun, prepErrs, err = prepareDryRunObjects(ctx, c, objects, ignoreRules)
		if err != nil {
			return nil, err
		}
		errs = append(errs, prepErrs...)
	}

	set, err := jsondiff.UnstructuredList(ctx, c, dryRunObjects, diffOpts...)
	if err != nil {
		errs = append(errs, err)
	}
	for _, d := range set {
		if u, ok := d.DesiredObject.(*unstructured.Unstructured); ok {
			if orig, ok := origByDryRun[u]; ok {
				d.DesiredObject = orig
			}
		}
	}
	return set, apierrutil.Reduce(apierrutil.NewAggregate(errs))
}

type compiledIgnoreRule struct {
	selector *jsondiff.SelectorRegex
	paths    []string
}

// prepareDryRunObjects aligns ignored JSON pointer paths on existing cluster
// resources with their live values so server-side dry-run patches do not fail
// validation or admission checks on ignored fields. Per-object errors are
// returned separately so graceful diffing can continue for other resources.
func prepareDryRunObjects(
	ctx context.Context,
	c client.Client,
	objects []*unstructured.Unstructured,
	ignoreRules jsondiff.IgnoreRules,
) ([]*unstructured.Unstructured, map[*unstructured.Unstructured]*unstructured.Unstructured, []error, error) {
	compiled := make([]compiledIgnoreRule, 0, len(ignoreRules))
	for _, rule := range ignoreRules {
		sr, err := jsondiff.NewSelectorRegex(rule.Selector)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to create ignore rule selector: %w", err)
		}
		compiled = append(compiled, compiledIgnoreRule{
			selector: sr,
			paths:    rule.Paths,
		})
	}

	exclusion := map[string]string{v2.DriftDetectionMetadataKey: v2.DriftDetectionDisabledValue}
	dryRunObjects := make([]*unstructured.Unstructured, 0, len(objects))
	origByDryRun := make(map[*unstructured.Unstructured]*unstructured.Unstructured)
	var errs []error

	for _, obj := range objects {
		if ssautil.AnyInMetadata(obj, exclusion) {
			dryRunObjects = append(dryRunObjects, obj)
			continue
		}

		var ignorePaths []string
		for _, rule := range compiled {
			if rule.selector.MatchUnstructured(obj) {
				ignorePaths = append(ignorePaths, rule.paths...)
			}
		}

		if len(ignorePaths) == 0 || slices.Contains(ignorePaths, jsondiff.IgnorePathRoot) {
			dryRunObjects = append(dryRunObjects, obj)
			continue
		}

		existingObj := &unstructured.Unstructured{}
		existingObj.SetGroupVersionKind(obj.GroupVersionKind())
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), existingObj); err != nil {
			// New resources or transient lookup errors are left for
			// jsondiff.UnstructuredList to handle.
			dryRunObjects = append(dryRunObjects, obj)
			continue
		}

		dryRunObj := obj.DeepCopy()
		if err := applyIgnorePathsToDryRunObject(dryRunObj, existingObj, ignorePaths); err != nil {
			errs = append(errs, fmt.Errorf("failed to apply ignore paths to dry-run object %s: %w", diff.ResourceName(obj), err))
			continue
		}
		dryRunObjects = append(dryRunObjects, dryRunObj)
		origByDryRun[dryRunObj] = obj
	}

	return dryRunObjects, origByDryRun, errs, nil
}

// applyIgnorePathsToDryRunObject updates dryRunObj in-place so that each
// ignored JSON pointer path matches existingObj (replacing with the live
// value, adding if present in existingObj under an existing map parent, or
// removing if absent in existingObj).
func applyIgnorePathsToDryRunObject(dryRunObj, existingObj *unstructured.Unstructured, ignorePaths []string) error {
	seen := make(map[string]struct{}, len(ignorePaths))
	var toReplace []struct {
		tokens []string
		value  any
	}
	var toRemove [][]string

	gvk := dryRunObj.GroupVersionKind()
	isSecret := gvk.Group == "" && gvk.Kind == "Secret"

	for _, p := range ignorePaths {
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}

		tokens, err := parseJSONPointer(p)
		if err != nil {
			return err
		}
		if len(tokens) == 0 {
			continue
		}

		liveVal, liveFound := lookupJSONTokens(existingObj.Object, tokens)

		// For Secrets, manifests may define stringData while ignore rules
		// target /data/<key>. Align by clearing stringData.<key> and copying
		// any live /data/<key> value into /data.
		if isSecret && len(tokens) == 2 && tokens[0] == "data" {
			if stringData, ok := dryRunObj.Object["stringData"].(map[string]any); ok {
				delete(stringData, tokens[1])
				if len(stringData) == 0 {
					delete(dryRunObj.Object, "stringData")
				}
			}
			if liveFound {
				if _, hasData := dryRunObj.Object["data"].(map[string]any); !hasData {
					dryRunObj.Object["data"] = map[string]any{}
				}
				toReplace = append(toReplace, struct {
					tokens []string
					value  any
				}{tokens: tokens, value: runtime.DeepCopyJSONValue(liveVal)})
				continue
			}
		}

		_, desiredFound := lookupJSONTokens(dryRunObj.Object, tokens)

		switch {
		case liveFound && desiredFound:
			toReplace = append(toReplace, struct {
				tokens []string
				value  any
			}{tokens: tokens, value: runtime.DeepCopyJSONValue(liveVal)})
		case !liveFound && desiredFound:
			toRemove = append(toRemove, tokens)
		case liveFound && !desiredFound:
			if hasMapParentTokens(dryRunObj.Object, tokens) {
				toReplace = append(toReplace, struct {
					tokens []string
					value  any
				}{tokens: tokens, value: runtime.DeepCopyJSONValue(liveVal)})
			}
		}
	}

	for _, r := range toReplace {
		setJSONTokens(dryRunObj.Object, r.tokens, r.value)
	}

	// Remove in reverse order (higher array indices / deeper paths first) so
	// removing an element never shifts indices for subsequent removals.
	sort.Slice(toRemove, func(i, j int) bool {
		return compareTokensDesc(toRemove[i], toRemove[j])
	})
	for _, tokens := range toRemove {
		removeJSONTokens(dryRunObj.Object, tokens)
	}

	return nil
}

func parseJSONPointer(pointer string) ([]string, error) {
	if pointer == "" {
		return nil, nil
	}
	if pointer[0] != '/' {
		return nil, fmt.Errorf("invalid JSON pointer %q: must start with '/'", pointer)
	}
	parts := strings.Split(pointer[1:], "/")
	for i, part := range parts {
		if strings.ContainsRune(part, '~') {
			part = strings.ReplaceAll(part, "~1", "/")
			part = strings.ReplaceAll(part, "~0", "~")
			parts[i] = part
		}
	}
	return parts, nil
}

func lookupJSONTokens(root any, tokens []string) (any, bool) {
	curr := root
	for _, tok := range tokens {
		switch node := curr.(type) {
		case map[string]any:
			v, ok := node[tok]
			if !ok {
				return nil, false
			}
			curr = v
		case []any:
			idx, err := strconv.Atoi(tok)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, false
			}
			curr = node[idx]
		default:
			return nil, false
		}
	}
	return curr, true
}

func hasMapParentTokens(root any, tokens []string) bool {
	if len(tokens) == 1 {
		_, isMap := root.(map[string]any)
		return isMap
	}
	parent, ok := lookupJSONTokens(root, tokens[:len(tokens)-1])
	if !ok {
		return false
	}
	_, isMap := parent.(map[string]any)
	return isMap
}

func setJSONTokens(root any, tokens []string, val any) {
	parent, ok := lookupJSONTokens(root, tokens[:len(tokens)-1])
	if !ok {
		return
	}
	last := tokens[len(tokens)-1]
	switch node := parent.(type) {
	case map[string]any:
		node[last] = val
	case []any:
		if idx, err := strconv.Atoi(last); err == nil && idx >= 0 && idx < len(node) {
			node[idx] = val
		}
	}
}

func removeJSONTokens(root any, tokens []string) {
	parent, ok := lookupJSONTokens(root, tokens[:len(tokens)-1])
	if !ok {
		return
	}
	last := tokens[len(tokens)-1]
	switch node := parent.(type) {
	case map[string]any:
		delete(node, last)
	case []any:
		idx, err := strconv.Atoi(last)
		if err != nil || idx < 0 || idx >= len(node) {
			return
		}
		updated := slices.Delete(node, idx, idx+1)
		// Write the shortened slice back into its grandparent.
		if len(tokens) == 1 {
			return
		}
		setJSONTokens(root, tokens[:len(tokens)-1], updated)
	}
}

func compareTokensDesc(a, b []string) bool {
	minLen := min(len(a), len(b))
	for i := range minLen {
		if a[i] == b[i] {
			continue
		}
		ai, aErr := strconv.Atoi(a[i])
		bi, bErr := strconv.Atoi(b[i])
		if aErr == nil && bErr == nil {
			return ai > bi
		}
		return a[i] > b[i]
	}
	return len(a) > len(b)
}

// ApplyDiff applies the changes described in the provided jsondiff.DiffSet to
// the Kubernetes cluster.
func ApplyDiff(ctx context.Context, config *helmaction.Configuration, diffSet jsondiff.DiffSet, fieldOwner string) (*ssa.ChangeSet, error) {
	cfg, err := config.RESTClientGetter.ToRESTConfig()
	if err != nil {
		return nil, err
	}
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		return nil, err
	}

	var toCreate, toPatch sortableDiffs
	for _, d := range diffSet {
		switch d.Type {
		case jsondiff.DiffTypeCreate:
			toCreate = append(toCreate, d)
		case jsondiff.DiffTypeUpdate:
			toPatch = append(toPatch, d)
		}
	}

	var (
		changeSet = ssa.NewChangeSet()
		errs      []error
	)

	sort.Sort(toCreate)
	for _, d := range toCreate {
		obj := d.DesiredObject.DeepCopyObject().(client.Object)
		if err := c.Create(ctx, obj, client.FieldOwner(fieldOwner)); err != nil {
			errs = append(errs, fmt.Errorf("%s creation failure: %w", diff.ResourceName(obj), err))
			continue
		}
		changeSet.Add(objectToChangeSetEntry(obj, ssa.CreatedAction))
	}

	sort.Sort(toPatch)
	for _, d := range toPatch {
		data, err := json.Marshal(d.Patch)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s patch failure: %w", diff.ResourceName(d.DesiredObject), err))
			continue
		}

		obj := d.DesiredObject.DeepCopyObject().(client.Object)
		patch := client.RawPatch(types.JSONPatchType, data)
		if err := c.Patch(ctx, obj, patch, client.FieldOwner(fieldOwner)); err != nil {
			if obj.GetObjectKind().GroupVersionKind().Kind == "Secret" {
				err = maskSensitiveErrData(err)
			}
			errs = append(errs, fmt.Errorf("%s patch failure: %w", diff.ResourceName(obj), err))
			continue
		}
		changeSet.Add(objectToChangeSetEntry(obj, ssa.ConfiguredAction))
	}

	return changeSet, apierrutil.NewAggregate(errs)
}

const (
	appManagedByLabel              = "app.kubernetes.io/managed-by"
	appManagedByHelm               = "Helm"
	helmReleaseNameAnnotation      = "meta.helm.sh/release-name"
	helmReleaseNamespaceAnnotation = "meta.helm.sh/release-namespace"
)

// setHelmMetadata sets the metadata on the given object to indicate that it is
// managed by Helm. This is safe to do, because we apply it to objects that
// originate from the Helm release itself.
// xref: https://github.com/helm/helm/blob/v3.13.2/pkg/action/validate.go
// xref: https://github.com/helm/helm/blob/v3.13.2/pkg/action/rollback.go#L186-L191
func setHelmMetadata(obj client.Object, rls *helmrelease.Release) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = make(map[string]string, 1)
	}
	labels[appManagedByLabel] = appManagedByHelm
	obj.SetLabels(labels)

	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string, 2)
	}
	annotations[helmReleaseNameAnnotation] = rls.Name
	annotations[helmReleaseNamespaceAnnotation] = rls.Namespace
	obj.SetAnnotations(annotations)
}

// objectToChangeSetEntry returns a ssa.ChangeSetEntry for the given object and
// action.
func objectToChangeSetEntry(obj client.Object, action ssa.Action) ssa.ChangeSetEntry {
	return ssa.ChangeSetEntry{
		ObjMetadata: object.ObjMetadata{
			GroupKind: obj.GetObjectKind().GroupVersionKind().GroupKind(),
			Name:      obj.GetName(),
			Namespace: obj.GetNamespace(),
		},
		GroupVersion: obj.GetObjectKind().GroupVersionKind().Version,
		Subject:      diff.ResourceName(obj),
		Action:       action,
	}
}

// maskSensitiveErrData masks potentially sensitive data from the error message
// returned by the Kubernetes API server.
// This avoids leaking any sensitive data in logs or other output when a patch
// operation fails.
func maskSensitiveErrData(err error) error {
	if apierrors.IsInvalid(err) {
		// The last part of the error message is the reason for the error.
		if i := strings.LastIndex(err.Error(), `:`); i != -1 {
			err = errors.New(strings.TrimSpace(err.Error()[i+1:]))
		}
	}
	return err
}

// sortableDiffs is a sortable slice of jsondiff.Diffs.
type sortableDiffs []*jsondiff.Diff

// Len returns the length of the slice.
func (s sortableDiffs) Len() int { return len(s) }

// Swap swaps the elements with indexes i and j.
func (s sortableDiffs) Swap(i, j int) { s[i], s[j] = s[j], s[i] }

// Less returns true if the element with index i should sort before the element
// with index j.
// The elements are sorted by GroupKind, Namespace and Name.
func (s sortableDiffs) Less(i, j int) bool {
	iDiff, jDiff := s[i], s[j]

	if !ssa.Equals(iDiff.GroupVersionKind().GroupKind(), jDiff.GroupVersionKind().GroupKind()) {
		return ssa.IsLessThan(iDiff.GroupVersionKind().GroupKind(), jDiff.GroupVersionKind().GroupKind())
	}

	if iDiff.GetNamespace() != jDiff.GetNamespace() {
		return iDiff.GetNamespace() < jDiff.GetNamespace()
	}

	return iDiff.GetName() < jDiff.GetName()
}

func replaceDisallowedFieldManagers(ctx context.Context, c client.Client, fieldOwner string, disallowedFieldManagers []string, obj *unstructured.Unstructured) error {
	existingObj := &unstructured.Unstructured{}
	existingObj.SetGroupVersionKind(obj.GroupVersionKind())
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), existingObj); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	fieldManagers := []ssa.FieldManager{}
	for _, fieldManager := range disallowedFieldManagers {
		fieldManagers = append(fieldManagers, ssa.FieldManager{
			Name:          fieldManager,
			OperationType: metav1.ManagedFieldsOperationApply,
		})
		fieldManagers = append(fieldManagers, ssa.FieldManager{
			Name:          fieldManager,
			OperationType: metav1.ManagedFieldsOperationUpdate,
		})
	}

	patches, err := ssa.PatchReplaceFieldsManagers(existingObj, fieldManagers, fieldOwner)
	if err != nil {
		return err
	}
	if len(patches) > 0 {
		rawPatch, err := json.Marshal(patches)
		if err != nil {
			return err
		}
		err = c.Patch(ctx, existingObj, client.RawPatch(types.JSONPatchType, rawPatch), client.FieldOwner(fieldOwner))
		if err != nil {
			return err
		}
	}
	return nil
}

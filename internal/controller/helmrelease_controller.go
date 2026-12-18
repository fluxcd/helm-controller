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

package controller

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/fluxcd/cli-utils/pkg/kstatus/polling"
	"github.com/fluxcd/cli-utils/pkg/kstatus/polling/clusterreader"
	"github.com/fluxcd/cli-utils/pkg/kstatus/polling/engine"
	celtypes "github.com/google/cel-go/common/types"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	apierrutil "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	aclv1 "github.com/fluxcd/pkg/apis/acl"
	"github.com/fluxcd/pkg/apis/meta"
	"github.com/fluxcd/pkg/auth"
	authutils "github.com/fluxcd/pkg/auth/utils"
	"github.com/fluxcd/pkg/cache"
	"github.com/fluxcd/pkg/chartutil"
	"github.com/fluxcd/pkg/runtime/acl"
	"github.com/fluxcd/pkg/runtime/cel"
	runtimeClient "github.com/fluxcd/pkg/runtime/client"
	"github.com/fluxcd/pkg/runtime/conditions"
	helper "github.com/fluxcd/pkg/runtime/controller"
	"github.com/fluxcd/pkg/runtime/events"
	"github.com/fluxcd/pkg/runtime/jitter"
	"github.com/fluxcd/pkg/runtime/logger"
	"github.com/fluxcd/pkg/runtime/object"
	"github.com/fluxcd/pkg/runtime/patch"
	fluxbroker "github.com/fluxcd/pkg/spiffe/brokerapi"
	"github.com/fluxcd/pkg/ssa"

	v2 "github.com/fluxcd/helm-controller/api/v2"
	intacl "github.com/fluxcd/helm-controller/internal/acl"
	"github.com/fluxcd/helm-controller/internal/action"
	"github.com/fluxcd/helm-controller/internal/digest"
	interrors "github.com/fluxcd/helm-controller/internal/errors"
	"github.com/fluxcd/helm-controller/internal/kube"
	"github.com/fluxcd/helm-controller/internal/loader"
	intreconcile "github.com/fluxcd/helm-controller/internal/reconcile"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
)

// +kubebuilder:rbac:groups=helm.toolkit.fluxcd.io,resources=helmreleases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=helm.toolkit.fluxcd.io,resources=helmreleases/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=helm.toolkit.fluxcd.io,resources=helmreleases/finalizers,verbs=get;create;update;patch;delete
// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=helmcharts,verbs=get;list;watch
// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=helmcharts/status,verbs=get
// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=ocirepositories,verbs=get;list;watch
// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=ocirepositories/status,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// HelmReleaseReconciler reconciles a HelmRelease object.
type HelmReleaseReconciler struct {
	client.Client
	events.Recorder
	helper.Metrics

	// Kubernetes configuration

	FieldManager                    string
	DisallowedFieldManagers         []string
	DefaultServiceAccount           string
	DefaultKubeConfigServiceAccount string
	GetClusterConfig                func() (*rest.Config, error)
	ClientOpts                      runtimeClient.Options
	KubeConfigOpts                  runtimeClient.KubeConfigOptions
	APIReader                       client.Reader
	TokenCache                      *cache.TokenCache
	SPIFFEBroker                    fluxbroker.Interface

	// Retry and requeue configuration

	DependencyRequeueInterval time.Duration
	ArtifactFetchRetries      int
	ArtifactFetchTimeout      time.Duration
	ArtifactServerTLSConfig   *tls.Config

	// Feature gates

	AdditiveCELDependencyCheck bool
	AllowExternalArtifact      bool
	DefaultToRetryOnFailure    bool
	DirectSourceFetch          bool
	DisableChartDigestTracking bool
}

const terminalErrorMessage = "Reconciliation failed terminally due to configuration error"

var (
	errWaitForDependency = errors.New("must wait for dependency")
	errWaitForChart      = errors.New("must wait for chart")
)

func (r *HelmReleaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	start := time.Now()
	log := ctrl.LoggerFrom(ctx)

	// Fetch the HelmRelease
	obj := &v2.HelmRelease{}
	if err := r.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !isValidChartRef(obj) {
		return ctrl.Result{}, reconcile.TerminalError(fmt.Errorf("invalid Chart reference"))
	}

	// Initialize the patch helper with the current version of the object.
	patchHelper := patch.NewSerialPatcher(obj, r.Client)

	// Always attempt to patch the object after each reconciliation.
	defer func() {
		if v, ok := meta.ReconcileAnnotationValue(obj.GetAnnotations()); ok {
			obj.Status.SetLastHandledReconcileRequest(v)
		}

		patchOpts := []patch.Option{
			patch.WithFieldOwner(r.FieldManager),
			patch.WithOwnedConditions{Conditions: intreconcile.OwnedConditions},
		}

		if errors.Is(retErr, reconcile.TerminalError(nil)) || (retErr == nil && (result.IsZero() || !result.Requeue)) {
			patchOpts = append(patchOpts, patch.WithStatusObservedGeneration{})
		}

		// We do not want to return these errors, but rather wait for the
		// designated RequeueAfter to expire and try again.
		// However, not returning an error will cause the patch helper to
		// patch the observed generation, which we do not want. So we ignore
		// these errors here after patching.
		retErr = interrors.Ignore(retErr, errWaitForDependency, errWaitForChart)

		if err := patchHelper.Patch(ctx, obj, patchOpts...); err != nil {
			if !obj.DeletionTimestamp.IsZero() {
				err = apierrutil.FilterOut(err, func(e error) bool { return apierrors.IsNotFound(e) })
			}
			retErr = apierrutil.Reduce(apierrutil.NewAggregate([]error{retErr, err}))
		}

		// Wait for the object to have synced in-cache after patching.
		// This is required to ensure that the next reconciliation will
		// operate on the patched object when an immediate reconcile is
		// requested.
		if err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 10*time.Second, true, r.waitForHistoryCacheSync(obj)); err != nil {
			log.Error(err, "failed to wait for object to sync in-cache after patching")
		}

		// Record the duration of the reconciliation.
		r.Metrics.RecordDuration(ctx, obj, start)
	}()

	// Examine if the object is under deletion.
	if !obj.ObjectMeta.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, obj)
	}

	// Add finalizer first if not exist to avoid the race condition
	// between init and delete.
	// Note: Finalizers in general can only be added when the deletionTimestamp
	// is not set.
	if !controllerutil.ContainsFinalizer(obj, v2.HelmReleaseFinalizer) {
		controllerutil.AddFinalizer(obj, v2.HelmReleaseFinalizer)
		return ctrl.Result{Requeue: true}, nil
	}

	// Return early if the object is suspended.
	if obj.Spec.Suspend {
		log.Info("reconciliation is suspended for this object")
		return ctrl.Result{}, nil
	}

	// Configure custom health checks.
	statusReader, err := cel.NewStatusReader(obj.Spec.HealthCheckExprs)
	if err != nil {
		errMsg := fmt.Sprintf("%s: %v", terminalErrorMessage, err)
		conditions.MarkFalse(obj, meta.ReadyCondition, meta.InvalidCELExpressionReason, "%s", errMsg)
		conditions.MarkStalled(obj, meta.InvalidCELExpressionReason, "%s", errMsg)
		obj.Status.ObservedGeneration = obj.Generation
		r.Eventf(obj, nil, corev1.EventTypeWarning, meta.InvalidCELExpressionReason, v2.ActionHealthCheck.String(), "%s", err.Error())
		return ctrl.Result{}, reconcile.TerminalError(err)
	}

	// Reconcile the HelmChart template.
	if err := r.reconcileChartTemplate(ctx, obj); err != nil {
		return ctrl.Result{}, err
	}

	return r.reconcileRelease(ctx, patchHelper, obj, statusReader)
}

func (r *HelmReleaseReconciler) reconcileRelease(ctx context.Context,
	patchHelper *patch.SerialPatcher, obj *v2.HelmRelease,
	newStatusReader func(apimeta.RESTMapper) engine.StatusReader) (ctrl.Result, error) {

	log := ctrl.LoggerFrom(ctx)

	// Check deprecated fields.
	if obj.GetRollback().Recreate {
		log.Info("warning: the .spec.rollback.recreate field is deprecated and has no effect. " +
			"for details, please see: https://github.com/fluxcd/helm-controller/issues/1300#issuecomment-3740272924")
	}

	// Mark the resource as under reconciliation.
	// We set Ready=Unknown down below after we assess the readiness of dependencies and the source.
	conditions.MarkReconciling(obj, meta.ProgressingReason, "Fulfilling prerequisites")
	if err := patchHelper.Patch(ctx, obj, patch.WithOwnedConditions{Conditions: intreconcile.OwnedConditions}, patch.WithFieldOwner(r.FieldManager)); err != nil {
		return ctrl.Result{}, err
	}

	// Confirm dependencies are Ready before proceeding.
	if c := len(obj.Spec.DependsOn); c > 0 {
		log.Info(fmt.Sprintf("checking %d dependencies", c))

		if err := r.checkDependencies(ctx, obj); err != nil {
			if acl.IsAccessDenied(err) {
				conditions.MarkStalled(obj, aclv1.AccessDeniedReason, "%s", err)
				conditions.MarkFalse(obj, meta.ReadyCondition, aclv1.AccessDeniedReason, "%s", err)
				conditions.Delete(obj, meta.ReconcilingCondition)
				r.Eventf(obj, nil, corev1.EventTypeWarning, aclv1.AccessDeniedReason, v2.ActionCheckDependencies.String(), "%s", err.Error())
				return ctrl.Result{}, reconcile.TerminalError(err)
			}

			// Check if this is a terminal error that should not trigger retries
			if errors.Is(err, reconcile.TerminalError(nil)) {
				errMsg := fmt.Sprintf("%s: %v", terminalErrorMessage, err)
				conditions.MarkFalse(obj, meta.ReadyCondition, meta.InvalidCELExpressionReason, "%s", errMsg)
				conditions.MarkStalled(obj, meta.InvalidCELExpressionReason, "%s", errMsg)
				r.Eventf(obj, nil, corev1.EventTypeWarning, meta.InvalidCELExpressionReason, v2.ActionCheckDependencies.String(), "%s", err.Error())
				return ctrl.Result{}, err
			}

			// Retry on transient errors.
			msg := fmt.Sprintf("dependencies do not meet ready condition (%s): retrying in %s",
				err.Error(), r.DependencyRequeueInterval.String())
			conditions.MarkFalse(obj, meta.ReadyCondition, v2.DependencyNotReadyReason, "%s", err)
			r.Eventf(obj, nil, corev1.EventTypeNormal, v2.DependencyNotReadyReason, v2.ActionCheckDependencies.String(), "%s", err.Error())
			log.Info(msg)

			// Exponential backoff would cause execution to be prolonged too much,
			// instead we requeue on a fixed interval.
			return ctrl.Result{RequeueAfter: r.DependencyRequeueInterval}, errWaitForDependency
		}

		log.Info("all dependencies are ready")
	}
	// Remove any stale corresponding Ready=False condition with Unknown.
	if conditions.HasAnyReason(obj, meta.ReadyCondition, v2.DependencyNotReadyReason) {
		conditions.MarkUnknown(obj, meta.ReadyCondition, meta.ProgressingReason, "reconciliation in progress")
	}

	// Get the source object containing the HelmChart.
	source, err := r.getSource(ctx, obj)
	if err != nil {
		if acl.IsAccessDenied(err) {
			conditions.MarkStalled(obj, aclv1.AccessDeniedReason, "%s", err)
			conditions.MarkFalse(obj, meta.ReadyCondition, aclv1.AccessDeniedReason, "%s", err)
			conditions.Delete(obj, meta.ReconcilingCondition)
			// The source could not be fetched, so fall back to the chartRef to
			// still attach a related object to the event.
			r.Eventf(obj, sourceRefObject(obj), corev1.EventTypeWarning, aclv1.AccessDeniedReason, v2.ActionResolveSource.String(), "%s", err.Error())

			// Recovering from this is not possible without a restart of the
			// controller or a change of spec, both triggering a new
			// reconciliation.
			return ctrl.Result{}, reconcile.TerminalError(err)
		}

		msg := fmt.Sprintf("could not get Source object: %s", err.Error())
		conditions.MarkFalse(obj, meta.ReadyCondition, v2.ArtifactFailedReason, "%s", msg)
		return ctrl.Result{}, err
	}
	// Remove any stale corresponding Ready=False condition with Unknown.
	if conditions.HasAnyReason(obj, meta.ReadyCondition, aclv1.AccessDeniedReason, v2.ArtifactFailedReason) {
		conditions.MarkUnknown(obj, meta.ReadyCondition, meta.ProgressingReason, "reconciliation in progress")
	}

	// Check if the source is ready.
	if ready, msg := isSourceReady(source); !ready {
		log.Info(msg)
		conditions.MarkFalse(obj, meta.ReadyCondition, "SourceNotReady", "%s", msg)
		// Do not requeue immediately, when the artifact is created
		// the watcher should trigger a reconciliation.
		return jitter.JitteredRequeueInterval(ctrl.Result{RequeueAfter: r.DependencyRequeueInterval}), errWaitForChart
	}
	// Remove any stale corresponding Ready=False condition with Unknown.
	if conditions.HasAnyReason(obj, meta.ReadyCondition, "SourceNotReady") {
		conditions.MarkUnknown(obj, meta.ReadyCondition, meta.ProgressingReason, "reconciliation in progress")
	}

	// Compose values based from the spec and references.
	values, err := chartutil.ChartValuesFromReferences(ctx,
		log,
		r.Client,
		obj.Namespace,
		obj.GetValues(),
		obj.Spec.ValuesFrom...)
	if err != nil {
		conditions.MarkFalse(obj, meta.ReadyCondition, "ValuesError", "%s", err)
		r.Eventf(obj, source, corev1.EventTypeWarning, "ValuesError", v2.ActionResolveValues.String(), "%s", err.Error())
		return ctrl.Result{}, err
	}
	// Remove any stale corresponding Ready=False condition with Unknown.
	if conditions.HasAnyReason(obj, meta.ReadyCondition, "ValuesError") {
		conditions.MarkUnknown(obj, meta.ReadyCondition, meta.ProgressingReason, "reconciliation in progress")
	}

	// Load chart from artifact.
	loadedChart, err := loader.SecureLoadChartFromURL(ctx, source.GetArtifact().URL, source.GetArtifact().Digest,
		r.ArtifactFetchRetries, r.ArtifactFetchTimeout, r.ArtifactServerTLSConfig)
	if err != nil {
		// Requeue at the dependency interval if the artifact is not found or
		// its digest doesn't match, as the source status may not be updated yet.
		if errors.Is(err, loader.ErrFileNotFound) || errors.Is(err, loader.ErrDigestMismatch) {
			cause := "artifact not found"
			if errors.Is(err, loader.ErrDigestMismatch) {
				cause = "artifact digest changed"
			}
			msg := fmt.Sprintf("Source not ready: %s. Retrying in %s", cause, r.DependencyRequeueInterval.String())
			conditions.MarkFalse(obj, meta.ReadyCondition, v2.ArtifactFailedReason, "%s", msg)
			log.Info(msg)
			return ctrl.Result{RequeueAfter: r.DependencyRequeueInterval}, errWaitForDependency
		}

		conditions.MarkFalse(obj, meta.ReadyCondition, v2.ArtifactFailedReason, "Could not load chart: %s", err)
		r.Eventf(obj, source, corev1.EventTypeWarning, v2.ArtifactFailedReason, v2.ActionResolveSource.String(), "%s", err.Error())
		return ctrl.Result{}, err
	}
	// Remove any stale corresponding Ready=False condition with Unknown.
	if conditions.HasAnyReason(obj, meta.ReadyCondition, v2.ArtifactFailedReason) {
		conditions.MarkUnknown(obj, meta.ReadyCondition, meta.ProgressingReason, "reconciliation in progress")
	}

	ociDigest, err := r.mutateChartWithSourceRevision(loadedChart, source)
	if err != nil {
		conditions.MarkFalse(obj, meta.ReadyCondition, "ChartMutateError", "%s", err)
		return ctrl.Result{}, err
	}

	// Build the REST client getter.
	getter, err := r.buildRESTClientGetter(ctx, obj)
	if err != nil {
		conditions.MarkFalse(obj, meta.ReadyCondition, "RESTClientError", "%s", err)
		return ctrl.Result{}, err
	}

	// Build resource manager for wait operations.
	resourceManager, err := r.newResourceManager(getter, newStatusReader)
	if err != nil {
		conditions.MarkFalse(obj, meta.ReadyCondition, "ResourceManagerError", "%s", err)
		return ctrl.Result{}, err
	}

	// Remove any stale corresponding Ready=False condition with Unknown.
	if conditions.HasAnyReason(obj, meta.ReadyCondition, "RESTClientError") {
		conditions.MarkUnknown(obj, meta.ReadyCondition, meta.ProgressingReason, "reconciliation in progress")
	}

	// If the release target configuration has changed, we need to uninstall the
	// previous release target first. If we did not do this, the installation would
	// fail due to resources already existing.

	if reason, changed := action.ReleaseTargetChanged(obj, loadedChart.Name()); changed && (reason != action.TargetChartName || obj.GetUpgrade().GetChartNameChangeStrategy() == v2.ChartNameChangeStrategyReinstall) {
		log.Info(fmt.Sprintf("release target configuration changed (%s): running uninstall for current release", reason))
		if err = r.reconcileUninstall(ctx, getter, obj, source); err != nil && !errors.Is(err, intreconcile.ErrNoLatest) {
			return ctrl.Result{}, err
		}
		obj.Status.ClearHistory()
		obj.Status.ClearFailures()
		obj.Status.StorageNamespace = ""
		return ctrl.Result{Requeue: true}, nil
	}

	// Set current storage namespace.
	obj.Status.StorageNamespace = obj.GetStorageNamespace()

	// Reset the failure count if the chart or values have changed.
	if reason, ok := action.MustResetFailures(obj, loadedChart.Metadata, values); ok {
		log.V(logger.DebugLevel).Info(fmt.Sprintf("resetting failure count (%s)", reason))
		obj.Status.ClearFailures()
	}

	// Set last attempt values.
	obj.Status.LastAttemptedGeneration = obj.Generation
	obj.Status.LastAttemptedRevision = loadedChart.Metadata.Version
	obj.Status.LastAttemptedRevisionDigest = ociDigest
	obj.Status.LastAttemptedConfigDigest = chartutil.DigestValues(digest.Canonical, values).String()
	obj.Status.LastAttemptedValuesChecksum = ""
	obj.Status.LastReleaseRevision = 0

	// Construct config factory for any further Helm actions.
	cfg, err := action.NewConfigFactory(getter,
		action.WithStorage(action.DefaultStorageDriver, obj.Status.StorageNamespace),
		action.WithStorageLog(action.NewTraceLogger(ctx)),
		action.WithResourceManager(resourceManager),
		action.WithWaitContext(ctx),
	)
	if err != nil {
		conditions.MarkFalse(obj, meta.ReadyCondition, "FactoryError", "%s", err)
		return ctrl.Result{}, err
	}
	// Remove any stale corresponding Ready=False condition with Unknown.
	if conditions.HasAnyReason(obj, meta.ReadyCondition, "FactoryError") {
		conditions.MarkUnknown(obj, meta.ReadyCondition, meta.ProgressingReason, "reconciliation in progress")
	}

	// Off we go!
	if err = intreconcile.NewAtomicRelease(patchHelper, cfg, r.Recorder, r.FieldManager, r.DisallowedFieldManagers, r.DefaultToRetryOnFailure).Reconcile(ctx, &intreconcile.Request{
		Object: obj,
		Source: source,
		Chart:  loadedChart,
		Values: values,
	}); err != nil {
		// Handle health check cancellation due to requeue.
		// Check if a new reconciliation request has been enqueued and the interrupt context was canceled.
		if enqueued, qes := helper.IsObjectEnqueued(ctx); enqueued {
			conditions.MarkFalse(obj, meta.ReadyCondition, meta.HealthCheckCanceledReason,
				"New reconciliation triggered by %s/%s/%s", qes.Kind, qes.Namespace, qes.Name)
			log.Info("New reconciliation triggered, canceling health checks", "trigger", qes)
			r.Eventf(obj, source, corev1.EventTypeNormal, meta.HealthCheckCanceledReason,
				v2.ActionHealthCheck.String(), "Health checks canceled due to new reconciliation triggered by %s/%s/%s",
				qes.Kind, qes.Namespace, qes.Name)
			return ctrl.Result{Requeue: true}, nil
		}
		switch {
		case errors.Is(err, intreconcile.ErrRetryAfterInterval):
			return jitter.JitteredRequeueInterval(ctrl.Result{RequeueAfter: obj.GetActiveRetry(r.DefaultToRetryOnFailure).GetRetryInterval()}), nil
		case errors.Is(err, intreconcile.ErrMustRequeue):
			return ctrl.Result{Requeue: true}, nil
		case interrors.IsOneOf(err, intreconcile.ErrExceededMaxRetries, intreconcile.ErrMissingRollbackTarget):
			err = reconcile.TerminalError(err)
		}
		return ctrl.Result{}, err
	}
	return jitter.JitteredRequeueInterval(ctrl.Result{RequeueAfter: obj.GetRequeueAfter()}), nil
}

// reconcileDelete deletes the v1.HelmChart of the v2.HelmRelease,
// and uninstalls the Helm release if the resource has not been suspended.
func (r *HelmReleaseReconciler) reconcileDelete(ctx context.Context, obj *v2.HelmRelease) (ctrl.Result, error) {
	// Only uninstall the release if the resource is not suspended.
	if !obj.Spec.Suspend {
		if err := r.reconcileReleaseDeletion(ctx, obj); err != nil {
			return ctrl.Result{}, err
		}
	}

	if !obj.DeletionTimestamp.IsZero() {
		// Delete any generated chart resource even if the HelmRelease is
		// suspended so it is not left orphaned after finalizer removal.
		if err := r.reconcileChartTemplate(ctx, obj); err != nil {
			if !obj.Spec.Suspend {
				return ctrl.Result{}, err
			}
			// For a suspended HelmRelease the chart deletion is best-effort:
			// suspending must remain a way to delete the object without
			// getting stuck on a failure that a retry cannot fix.
			r.Eventf(obj, nil, corev1.EventTypeWarning, "ChartDeletionFailed", v2.ActionReconcile.String(),
				"failed to delete chart of suspended HelmRelease: %s", err.Error())
		}

		// Remove our finalizer from the list.
		controllerutil.RemoveFinalizer(obj, v2.HelmReleaseFinalizer)

		// Cleanup caches.
		r.TokenCache.DeleteEventsForObject(v2.HelmReleaseKind,
			obj.GetName(), obj.GetNamespace(), cache.OperationReconcile)

		// Stop reconciliation as the object is being deleted.
		return ctrl.Result{}, nil
	}

	return ctrl.Result{Requeue: true}, nil
}

// reconcileReleaseDeletion handles the deletion of a HelmRelease resource.
//
// Before uninstalling the release, it will check if the current configuration
// allows for uninstallation. If this is not the case, for example because a
// Secret reference is missing, it will skip the uninstallation gracefully.
//
// If the release is uninstalled successfully, the HelmRelease resource will
// be marked as ready and the current status will be cleared. If the release
// cannot be uninstalled, the HelmRelease resource will be marked as not ready
// and the error will be recorded in the status.
//
// Any returned error signals that the release could not be uninstalled, and
// the reconciliation should be retried.
func (r *HelmReleaseReconciler) reconcileReleaseDeletion(ctx context.Context, obj *v2.HelmRelease) error {
	// If the release is not marked for deletion, we should not attempt to
	// uninstall it.
	if obj.DeletionTimestamp.IsZero() {
		return fmt.Errorf("refusing to uninstall Helm release: deletion timestamp is not set")
	}

	// If the release has not been installed yet, we can skip the uninstallation.
	if obj.Status.StorageNamespace == "" {
		ctrl.LoggerFrom(ctx).Info("skipping Helm release uninstallation: no storage namespace configured")
		return nil
	}

	// Build client getter.
	getter, err := r.buildRESTClientGetter(ctx, obj)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Without a Secret reference, we cannot get a REST client
			// to uninstall the release.
			ctrl.LoggerFrom(ctx).Error(err, "skipping Helm release uninstallation")
			return nil
		}

		conditions.MarkFalse(obj, meta.ReadyCondition, v2.UninstallFailedReason,
			"failed to build REST client getter to uninstall release: %s", err)
		return err
	}

	// Confirm any ServiceAccount used for impersonation exists before
	// attempting to uninstall.
	// If the ServiceAccount does not exist, for example, because the
	// namespace is being terminated, we should not attempt to uninstall the
	// release.
	if obj.Spec.KubeConfig == nil {
		cfg, err := getter.ToRESTConfig()
		if err != nil {
			// This should never happen.
			return err
		}

		if serviceAccount := cfg.Impersonate.UserName; serviceAccount != "" {
			i := strings.LastIndex(serviceAccount, ":")
			if i != -1 {
				serviceAccount = serviceAccount[i+1:]
			}

			if err = r.Client.Get(ctx, types.NamespacedName{
				Namespace: obj.GetNamespace(),
				Name:      serviceAccount,
			}, &corev1.ServiceAccount{}); err != nil {
				if client.IgnoreNotFound(err) == nil {
					// Without a ServiceAccount reference, we cannot confirm
					// the ServiceAccount exists.
					ctrl.LoggerFrom(ctx).Error(err, "skipping Helm release uninstallation")
					return nil
				}

				conditions.MarkFalse(obj, meta.ReadyCondition, v2.UninstallFailedReason,
					"failed to confirm ServiceAccount '%s' can be used to uninstall release: %s", serviceAccount, err)
				return err
			}
		}
	}

	// Attempt to uninstall the release.
	if err = r.reconcileUninstall(ctx, getter, obj, nil); err != nil && !errors.Is(err, intreconcile.ErrNoLatest) {
		return err
	}
	if err == nil {
		ctrl.LoggerFrom(ctx).Info("uninstalled Helm release for deleted resource")
	}

	// Truncate the current release details in the status.
	obj.Status.ClearHistory()
	obj.Status.StorageNamespace = ""

	return nil
}

// reconcileChartTemplate reconciles the HelmChart template from the HelmRelease.
// Effectively, this means that the HelmChart resource is created, updated or
// deleted based on the state of the HelmRelease.
func (r *HelmReleaseReconciler) reconcileChartTemplate(ctx context.Context, obj *v2.HelmRelease) error {
	return intreconcile.NewHelmChartTemplate(r.Client, r.Recorder, r.FieldManager).Reconcile(ctx, &intreconcile.Request{
		Object: obj,
	})
}

func (r *HelmReleaseReconciler) reconcileUninstall(ctx context.Context, getter genericclioptions.RESTClientGetter, obj *v2.HelmRelease, source sourcev1.Source) error {
	// Construct config factory for current release first to validate
	// storage configuration before building the resource manager.
	cfg, err := action.NewConfigFactory(getter,
		action.WithStorage(action.DefaultStorageDriver, obj.Status.StorageNamespace),
		action.WithStorageLog(action.NewTraceLogger(ctx)),
		action.WithWaitContext(ctx),
	)
	if err != nil {
		conditions.MarkFalse(obj, meta.ReadyCondition, "ConfigFactoryErr", "%s", err)
		return err
	}

	// Build resource manager for wait operations during uninstall.
	resourceManager, err := r.newResourceManager(getter, nil)
	if err != nil {
		conditions.MarkFalse(obj, meta.ReadyCondition, v2.UninstallFailedReason,
			"failed to build resource manager to uninstall release: %s", err)
		return err
	}
	cfg.NewResourceManager = resourceManager

	// Run uninstall.
	return intreconcile.NewUninstall(cfg, r.Recorder).Reconcile(ctx, &intreconcile.Request{Object: obj, Source: source})
}

// checkDependencies checks if the dependencies of the current HelmRelease are ready.
// To be considered ready, a dependencies must meet the following criteria:
// - The dependency exists in the API server.
// - The CEL expression (if provided) must evaluate to true.
// - The dependency observed generation must match the current generation.
// - The dependency Ready condition must be true.
func (r *HelmReleaseReconciler) checkDependencies(ctx context.Context, obj *v2.HelmRelease) error {
	// Convert the HelmRelease object to Unstructured for CEL evaluation.
	objMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return fmt.Errorf("failed to convert HelmRelease to unstructured: %w", err)
	}

	for _, depRef := range obj.Spec.DependsOn {
		depName := types.NamespacedName{
			Namespace: depRef.Namespace,
			Name:      depRef.Name,
		}
		if depName.Namespace == "" {
			depName.Namespace = obj.GetNamespace()
		}
		if !intacl.AllowCrossNamespaceRef && depName.Namespace != obj.GetNamespace() {
			return acl.AccessDeniedError(fmt.Sprintf(
				"cross-namespace references are not allowed: cannot access dependency '%s'", depName))
		}

		// Check if the dependency exists by querying
		// the API server bypassing the cache.
		dep := &v2.HelmRelease{}
		if err := r.APIReader.Get(ctx, depName, dep); err != nil {
			return fmt.Errorf("unable to get '%s' dependency: %w", depName, err)
		}

		// Evaluate the CEL expression (if specified) to determine if the dependency is ready.
		if depRef.ReadyExpr != "" {
			ready, err := r.evalReadyExpr(ctx, depRef.ReadyExpr, objMap, dep)
			if err != nil {
				return err
			}
			if !ready {
				return fmt.Errorf("dependency '%s' is not ready according to readyExpr eval", depName)
			}
		}

		// Skip the built-in readiness check if the CEL expression is provided
		// and the AdditiveCELDependencyCheck feature gate is not enabled.
		if depRef.ReadyExpr != "" && !r.AdditiveCELDependencyCheck {
			continue
		}

		// Check if the dependency observed generation is up to date
		// and if the dependency is in a ready state.
		if dep.Generation != dep.Status.ObservedGeneration || !conditions.IsTrue(dep, meta.ReadyCondition) {
			return fmt.Errorf("dependency '%s' is not ready", depName)
		}
	}
	return nil
}

// evalReadyExpr evaluates the CEL expression for the dependency readiness check.
func (r *HelmReleaseReconciler) evalReadyExpr(
	ctx context.Context,
	expr string,
	selfMap map[string]any,
	dep *v2.HelmRelease,
) (bool, error) {
	const (
		selfName = "self"
		depName  = "dep"
	)

	celExpr, err := cel.NewExpression(expr,
		cel.WithCompile(),
		cel.WithOutputType(celtypes.BoolType),
		cel.WithStructVariables(selfName, depName))
	if err != nil {
		return false, reconcile.TerminalError(fmt.Errorf("failed to evaluate dependency %s: %w", dep.Name, err))
	}

	depMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(dep)
	if err != nil {
		return false, fmt.Errorf("failed to convert %s object to map: %w", depName, err)
	}

	vars := map[string]any{
		selfName: selfMap,
		depName:  depMap,
	}

	return celExpr.EvaluateBoolean(ctx, vars)
}

func (r *HelmReleaseReconciler) buildRESTClientGetter(ctx context.Context, obj *v2.HelmRelease) (genericclioptions.RESTClientGetter, error) {
	opts := []kube.Option{
		kube.WithNamespace(obj.GetReleaseNamespace()),
		kube.WithClientOptions(r.ClientOpts),
		// When ServiceAccountName is empty, it will fall back to the configured
		// default. If this is not configured either, this option will result in
		// a no-op.
		kube.WithImpersonate(obj.Spec.ServiceAccountName, obj.GetNamespace()),
		kube.WithPersistent(obj.UsePersistentClient()),
	}

	// No kubeconfig specified, use in-cluster config.
	kc := obj.Spec.KubeConfig
	if kc == nil {
		cfg, err := r.GetClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("could not get in-cluster REST config: %w", err)
		}
		return kube.NewMemoryRESTClientGetter(cfg, opts...), nil
	}

	// If a kubeconfig is specified, we need to create a REST client getter
	// based on the kubeconfig.
	var restConfig *rest.Config
	var err error
	switch {
	case kc.ConfigMapRef != nil && kc.SecretRef == nil:
		var opts []authutils.Option
		if r.DefaultKubeConfigServiceAccount != "" {
			opts = append(opts, authutils.WithDefaultServiceAccount(r.DefaultKubeConfigServiceAccount))
		}
		authOpts := []auth.Option{
			auth.WithObject(v2.GroupVersion.Group, v2.HelmReleaseKind, obj),
			auth.WithSPIFFEBrokerAPI(r.SPIFFEBroker),
		}
		if r.TokenCache != nil {
			authOpts = append(authOpts,
				auth.WithCache(*r.TokenCache),
				auth.WithCacheOperation(cache.OperationReconcile))
		}
		opts = append(opts, authutils.WithAuthOptions(authOpts...))
		restConfig, err = authutils.GetRESTConfig(ctx, *kc, r.Client, opts...)
	case kc.SecretRef != nil && kc.ConfigMapRef == nil:
		secretName := types.NamespacedName{
			Namespace: obj.GetNamespace(),
			Name:      obj.Spec.KubeConfig.SecretRef.Name,
		}
		var secret corev1.Secret
		if err := r.Get(ctx, secretName, &secret); err != nil {
			return nil, fmt.Errorf("could not get KubeConfig secret '%s': %w", secretName, err)
		}
		restConfig, err = kube.ConfigFromSecret(ctx, &secret, obj.Spec.KubeConfig.SecretRef.Key, r.KubeConfigOpts)
	default:
		return nil, errors.New("exactly one of .spec.kubeConfig.configMapRef or spec.kubeConfig.secretRef must be set")
	}
	if err != nil {
		return nil, err
	}
	return kube.NewMemoryRESTClientGetter(restConfig, opts...), nil
}

// getSourceClient returns the client.Reader to use for fetching source objects.
// When DirectSourceFetch is enabled, it returns the APIReader to fetch directly
// from the API server, otherwise it returns the cached Client.
func (r *HelmReleaseReconciler) getSourceClient() client.Reader {
	if r.DirectSourceFetch {
		return r.APIReader
	}
	return r.Client
}

// sourceRefObject returns a minimal object for the source referenced by the
// HelmRelease's chartRef, applying the same defaults as
// GetHelmChartReference. It is used as the related object of an event when the
// source itself could not be resolved, for example because access to it was
// denied.
func sourceRefObject(obj *v2.HelmRelease) runtime.Object {
	ref := obj.Spec.ChartRef
	if ref == nil {
		return nil
	}
	kind := ref.Kind
	if kind == "" {
		kind = sourcev1.HelmChartKind
	}
	apiVersion := ref.APIVersion
	if apiVersion == "" {
		apiVersion = sourcev1.GroupVersion.String()
	}
	namespace := ref.Namespace
	if namespace == "" {
		namespace = obj.GetNamespace()
	}
	return &metav1.PartialObjectMetadata{
		Kind:       kind,
		APIVersion: apiVersion,
		Name:       ref.Name,
		Namespace:  namespace,
	}
}

// getSource returns the source object containing the Helm chart, either by
// using the chartRef in the spec, or by looking up the reference in the
// status object.
// It returns the source object or an error.
func (r *HelmReleaseReconciler) getSource(ctx context.Context, obj *v2.HelmRelease) (sourcev1.Source, error) {
	var ref *v2.HelmChartReference
	if obj.HasChartRef() {
		if obj.Spec.ChartRef.Kind == sourcev1.OCIRepositoryKind {
			return r.getSourceFromOCIRef(ctx, obj)
		}
		if obj.Spec.ChartRef.Kind == sourcev1.ExternalArtifactKind {
			return r.getSourceFromExternalArtifact(ctx, obj)
		}
		ref = obj.GetHelmChartReference()
	} else {
		ref = obj.Status.GetHelmChartReference()
	}
	if ref == nil {
		return nil, fmt.Errorf("no Helm chart reference found")
	}

	if err := intacl.AllowsAccessTo(obj, ref); err != nil {
		return nil, err
	}

	if ref.Kind == sourcev1.OCIRepositoryKind {
		or := sourcev1.OCIRepository{}
		if err := r.getSourceClient().Get(ctx, ref.GetObjectKey(), &or); err != nil {
			return nil, err
		}
		return &or, nil
	}

	hc := sourcev1.HelmChart{}
	if err := r.getSourceClient().Get(ctx, ref.GetObjectKey(), &hc); err != nil {
		return nil, err
	}
	return &hc, nil
}

func (r *HelmReleaseReconciler) getSourceFromOCIRef(ctx context.Context, obj *v2.HelmRelease) (sourcev1.Source, error) {
	ref := obj.GetHelmChartReference()

	if err := intacl.AllowsAccessTo(obj, ref); err != nil {
		return nil, err
	}

	or := sourcev1.OCIRepository{}
	if err := r.getSourceClient().Get(ctx, ref.GetObjectKey(), &or); err != nil {
		return nil, err
	}
	return &or, nil
}

func (r *HelmReleaseReconciler) getSourceFromExternalArtifact(ctx context.Context, obj *v2.HelmRelease) (sourcev1.Source, error) {
	ref := obj.GetHelmChartReference()

	if err := intacl.AllowsAccessTo(obj, ref); err != nil {
		return nil, err
	}

	// Check if ExternalArtifact kind is allowed.
	if obj.Spec.ChartRef.Kind == sourcev1.ExternalArtifactKind && !r.AllowExternalArtifact {
		msg := fmt.Sprintf("can't access '%s', %s feature gate is disabled",
			ref, helper.FeatureGateExternalArtifact)
		return nil, acl.AccessDeniedError(msg)
	}

	or := sourcev1.ExternalArtifact{}
	if err := r.getSourceClient().Get(ctx, ref.GetObjectKey(), &or); err != nil {
		return nil, err
	}
	return &or, nil
}

// waitForHistoryCacheSync returns a function that can be used to wait for the
// cache backing the Kubernetes client to be in sync with the current state of
// the v2.HelmRelease.
// This is a trade-off between not caching at all, and introducing a slight
// delay to ensure we always have the latest history state.
func (r *HelmReleaseReconciler) waitForHistoryCacheSync(obj *v2.HelmRelease) wait.ConditionWithContextFunc {
	newObj := &v2.HelmRelease{}
	return func(ctx context.Context) (bool, error) {
		if err := r.Get(ctx, client.ObjectKeyFromObject(obj), newObj); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}
		return apiequality.Semantic.DeepEqual(obj.Status.History, newObj.Status.History), nil
	}
}

func isSourceReady(obj sourcev1.Source) (bool, string) {
	if o, ok := obj.(*sourcev1.ExternalArtifact); ok {
		if obj.GetArtifact() == nil {
			return false, fmt.Sprintf("ExternalArtifact '%s/%s' is not ready: does not have an artifact",
				o.GetNamespace(), o.GetName())
		}
		return true, ""
	}
	if o, ok := obj.(conditions.Getter); ok {
		return isReady(o, obj.GetArtifact())
	}
	return false, fmt.Sprintf("unknown sourcev1 type: %T", obj)
}

func isReady(obj conditions.Getter, artifact *meta.Artifact) (bool, string) {
	observedGen, err := object.GetStatusObservedGeneration(obj)
	if err != nil {
		return false, err.Error()
	}

	kind := obj.GetObjectKind().GroupVersionKind().Kind

	switch {
	case obj.GetGeneration() != observedGen:
		msg := "latest generation of object has not been reconciled"

		if conditions.IsFalse(obj, meta.ReadyCondition) {
			msg = conditions.GetMessage(obj, meta.ReadyCondition)
		}
		return false, fmt.Sprintf("%s '%s/%s' is not ready: %s",
			kind, obj.GetNamespace(), obj.GetName(), msg)
	case conditions.IsStalled(obj):
		return false, fmt.Sprintf("%s '%s/%s' is not ready: %s",
			kind, obj.GetNamespace(), obj.GetName(), conditions.GetMessage(obj, meta.StalledCondition))
	case artifact == nil:
		return false, fmt.Sprintf("%s '%s/%s' is not ready: %s",
			kind, obj.GetNamespace(), obj.GetName(), "does not have an artifact")
	default:
		return true, ""
	}
}

func isValidChartRef(obj *v2.HelmRelease) bool {
	return (obj.HasChartRef() && !obj.HasChartTemplate()) ||
		(!obj.HasChartRef() && obj.HasChartTemplate())
}

// mutateChartWithSourceRevision mutates the chart version by appending the
// digest part of the source revision to the chart version metadata.
// It returns the digest that was appended, or an error if the mutation failed.
func (r *HelmReleaseReconciler) mutateChartWithSourceRevision(chart *chart.Chart, source sourcev1.Source) (string, error) {
	if !isSourceWithRevisionDigest(source) {
		// Clear any previously set digest in status
		// if the source revision does not contain a digest.
		return "", nil
	}
	ver, err := semver.NewVersion(chart.Metadata.Version)
	if err != nil {
		return "", fmt.Errorf("invalid chart version %s", chart.Metadata.Version)
	}

	var revDigest string
	revision := source.GetArtifact().Revision
	tagVer, isSemverTag := parseSemverFromTag(revision)
	switch {
	case isSemverTag:
		tagDigestPair := strings.Split(revision, "@")
		if len(tagDigestPair) != 2 || !tagVer.Equal(ver) {
			return "", fmt.Errorf("artifact revision %s does not match chart version %s", tagDigestPair[0], chart.Metadata.Version)
		}
		// The digest should be in format <algorithm>:<digest>
		sha, err := extractDigestSubString(tagDigestPair[1])
		if err != nil {
			return "", err
		}
		// add the digest to the chart version to make sure mutable tags are detected
		*ver, err = ver.SetMetadata(sha)
		if err != nil {
			return "", err
		}
		revDigest = tagDigestPair[1]
	default:
		// default to the digest
		sha, err := extractDigestSubString(revision)
		if err != nil {
			return "", err
		}
		*ver, err = ver.SetMetadata(sha)
		if err != nil {
			return "", err
		}
		revDigest = revision
	}

	if !r.DisableChartDigestTracking {
		chart.Metadata.Version = ver.String()
	}

	return revDigest, nil
}

// isSourceWithRevisionDigest returns true if the source
// is of a type that supports immutable revisions,
// such as OCIRepository or ExternalArtifact.
func isSourceWithRevisionDigest(source sourcev1.Source) bool {
	if _, ok := source.(*sourcev1.OCIRepository); ok {
		return true
	}
	if _, ok := source.(*sourcev1.ExternalArtifact); ok {
		// ExternalArtifact revision can be a semantic version or a digest.
		// We only want to mutate the chart version if the revision contains a digest.
		if source.GetArtifact() != nil &&
			strings.Contains(source.GetArtifact().Revision, ":") {
			return true
		}
	}
	return false
}

// parseSemverFromTag attempts to parse a semver version from a tag
// in the <version>@<algorithm>:<digest> or <version> format.
// It returns the parsed semver version, or nil if the tag does not
// contain a valid semver version. The boolean return value indicates
// whether the parsing was successful.
func parseSemverFromTag(tag string) (*semver.Version, bool) {
	semverCandidate := tag
	if strings.Contains(tag, "@") {
		tagDigestPair := strings.Split(tag, "@")
		// Replace '+' with '_' for OCI tag semver compatibility
		// per https://github.com/helm/helm/blob/v3.14.4/pkg/registry/client.go#L45-L50
		semverCandidate = strings.ReplaceAll(tagDigestPair[0], "_", "+")
	}
	ver, err := semver.NewVersion(semverCandidate)
	if err != nil {
		return nil, false
	}
	return ver, true
}

func extractDigestSubString(revision string) (string, error) {
	var sha string
	// expects a revision in the <algorithm>:<digest> format
	if pair := strings.Split(revision, ":"); len(pair) != 2 {
		return "", fmt.Errorf("invalid artifact revision %s", revision)
	} else {
		sha = pair[1]
	}
	if len(sha) < 12 {
		return "", fmt.Errorf("invalid artifact revision %s", revision)
	}
	return sha[0:12], nil
}

func extractDigest(revision string) string {
	if strings.Contains(revision, "@") {
		// expects a revision in the <version>@<algorithm>:<digest> format
		tagDigestPair := strings.Split(revision, "@")
		if len(tagDigestPair) != 2 {
			return ""
		}
		return tagDigestPair[1]
	} else {
		// revision in the <algorithm>:<digest> format
		return revision
	}
}

// newResourceManager creates a constructor for a new SSA ResourceManager with
// custom status readers for wait operations taking additional status readers
// as parameters. The additional status readers can for example be used to
// conditionally append built-in status readers based on API fields, such as
// DisableWaitForJobs (should append the custom built-in Job status reader when
// this field is false). This argument is left for lazy injection because
// different Helm actions may have different field values in the HelmRelease
// spec. Which Helm action will use the ResourceManager is not known at the time
// when this function is called.
func (r *HelmReleaseReconciler) newResourceManager(
	getter genericclioptions.RESTClientGetter,
	newStatusReader func(apimeta.RESTMapper) engine.StatusReader,
) (func(sr ...action.NewStatusReaderFunc) *ssa.ResourceManager, error) {

	// Build controller-runtime client.
	restConfig, err := getter.ToRESTConfig()
	if err != nil {
		return nil, err
	}
	c, err := client.New(restConfig, client.Options{})
	if err != nil {
		return nil, err
	}

	// Get REST mapper for later use.
	restMapper, err := getter.ToRESTMapper()
	if err != nil {
		return nil, err
	}

	// Return constructor function.
	return func(sr ...action.NewStatusReaderFunc) *ssa.ResourceManager {
		var statusReaders []engine.StatusReader

		// Spec-defined status readers have precedence.
		if newStatusReader != nil {
			statusReaders = append(statusReaders, newStatusReader(restMapper))
		}

		// Additional built-in status readers come last.
		for _, f := range sr {
			statusReaders = append(statusReaders, f(restMapper))
		}

		// Build poller.
		poller := polling.NewStatusPoller(c, restMapper, polling.Options{
			CustomStatusReaders: statusReaders,
			// The kustomize-controller has an opt-out feature gate that enables
			// this direct cluster reader: DisableStatusPollerCache.
			ClusterReaderFactory: engine.ClusterReaderFactoryFunc(clusterreader.NewDirectClusterReader),
		})

		// Build resource manager.
		return ssa.NewResourceManager(c, poller, ssa.Owner{})
	}, nil
}

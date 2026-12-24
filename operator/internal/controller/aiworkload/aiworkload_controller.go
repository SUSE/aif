/*
Copyright 2025.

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

package aiworkload

import (
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	log "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
	"github.com/SUSE/aif-operator/internal/credentials"
	"github.com/SUSE/aif-operator/internal/infra/helm"
	"github.com/SUSE/aif-operator/internal/infra/rancher"
)

const aiWorkloadFinalizer = "ai-factory.suse.com/cleanup"

const (
	conditionTypeReady              = "Ready"
	conditionTypeDependencyExcluded = "DependencyExcluded"
	reasonClusterRepoNotReady       = "ClusterRepoNotReady"
	reasonReconciled                = "Reconciled"
	// Deletion-path (uninstall safety-net) reasons, surfaced on the terminating CR.
	reasonAwaitingUninstall = "AwaitingUninstall"
	reasonUninstalling      = "Uninstalling"
)

// setCondition upserts a status condition on the AIWorkload, mirroring the
// InstallAIExtension controller's helper. meta.SetStatusCondition handles
// LastTransitionTime and de-duplication.
func setCondition(conditions *[]metav1.Condition, condType string, status metav1.ConditionStatus, reason, message string, generation int64) {
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: generation,
	})
}

// refusalReasons are the Ready reasons refuseRender sets: the spec is rejected
// (or, for CRDOutdated, can't be rendered until an admin upgrades the CRD), so
// an in-flight operation can't succeed (see operationOutcome).
var refusalReasons = map[string]bool{
	reasonRollbackDisabled:   true,
	reasonLockedValueChanged: true,
	reasonInvalidValuesFrom:  true,
	reasonCRDOutdated:        true,
}

// renderRefused reports whether Ready records a refusal (see refuseRender) of
// the current generation.
func renderRefused(w *aiplatformv1alpha1.AIWorkload) bool {
	c := meta.FindStatusCondition(w.Status.Conditions, conditionTypeReady)
	return c != nil && c.Status == metav1.ConditionFalse && c.ObservedGeneration == w.Generation && refusalReasons[c.Reason]
}

// refuseRender records that this pass will not render the spec: Ready=False
// with reason and a Warning event when the reason or message is new (so a
// steady refusal doesn't emit an event per reconcile). A Running or Degraded
// workload becomes Degraded, since its previous release keeps running;
// otherwise the phase is Failed (see refusedPhase).
func (r *AIWorkloadReconciler) refuseRender(w *aiplatformv1alpha1.AIWorkload, reason, message string) {
	message = truncateForCondition(message)
	if c := meta.FindStatusCondition(w.Status.Conditions, conditionTypeReady); c == nil || c.Reason != reason || c.Message != message {
		r.event(w, corev1.EventTypeWarning, reason, "%s", message)
	}
	setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionFalse, reason, message, w.Generation)
	w.Status.Phase = refusedPhase(w)
}

// refusedPhase is the phase of a workload whose spec can't be rendered: Degraded
// while its previous release keeps running, otherwise Failed (subject to the
// initial grace window).
func refusedPhase(w *aiplatformv1alpha1.AIWorkload) aiplatformv1alpha1.AIWorkloadPhase {
	switch w.Status.Phase {
	case aiplatformv1alpha1.AIWorkloadPhaseRunning, aiplatformv1alpha1.AIWorkloadPhaseDegraded:
		return aiplatformv1alpha1.AIWorkloadPhaseDegraded
	}
	return guardPhaseTransition(aiplatformv1alpha1.AIWorkloadPhaseFailed, w.Status.Phase, w.CreationTimestamp.Time)
}

// truncateForCondition bounds a message so it cannot overflow the CRD's
// 32768-byte condition.message cap or flood the log. Fetch errors can carry a
// whole HTML error page from an ingress or service mesh.
func truncateForCondition(s string) string {
	const max = 1024
	if len(s) <= max {
		return s
	}
	return s[:max] + "… (truncated)"
}

var (
	bundleDeploymentGVK = schema.GroupVersionKind{Group: "fleet.cattle.io", Version: "v1alpha1", Kind: "BundleDeployment"}
	bundleGVK           = schema.GroupVersionKind{Group: "fleet.cattle.io", Version: "v1alpha1", Kind: "Bundle"}
	helmOpGVK           = schema.GroupVersionKind{Group: "fleet.cattle.io", Version: "v1alpha1", Kind: "HelmOp"}
	fleetClusterGVK     = schema.GroupVersionKind{Group: "fleet.cattle.io", Version: "v1alpha1", Kind: "Cluster"}
	fleetNamespaces     = []string{"fleet-local", "fleet-default"}
)

// AIWorkloadReconciler reconciles AIWorkload objects.
type AIWorkloadReconciler struct {
	client.Client
	// APIReader reads directly from the API server, bypassing the manager's
	// cache. Used to poll App/Helm release-owned workload controllers so those
	// types do not need cluster-wide informers (or `watch` RBAC) just to derive a
	// phase. See helmManagedControllers.
	APIReader         client.Reader
	Scheme            *runtime.Scheme
	OperatorNamespace string
	// ChartFetcher reads chart content using the repository's own credentials.
	ChartFetcher rancher.ChartFetcher
	Uninstaller  AppUninstaller
	Recorder     record.EventRecorder
	// ChartPuller downloads chart archives from http/oci repos for components
	// rendered as embedded-chart Bundles. nil means the Helm SDK default (see chartPuller).
	ChartPuller chartArchivePuller
	// ClusterFacts resolves automatic Blueprint values (ingress IP, default
	// IngressClass). nil means rancherClusterFacts over the uncached reader.
	ClusterFacts ClusterFacts
	// FleetCapabilities reports optional Fleet features. nil means detection
	// from the Fleet CRDs over the uncached reader, cached per reconciler.
	FleetCapabilities FleetCapabilities

	defaultFleetCapsOnce sync.Once
	defaultFleetCaps     FleetCapabilities

	// GitOps workloads share a publishing branch. Serialize the controller's
	// clone/commit/push operations so concurrent reconciles build on each other.
	gitWriteMu sync.Mutex

	// fleetClusterForbiddenOnce limits the "cannot read Fleet Clusters" log to
	// once per process; see bundleDeploymentClusterID.
	fleetClusterForbiddenOnce sync.Once

	// now overrides the clock in tests; nil means time.Now.
	now func() time.Time
}

// event records a Kubernetes event, tolerating a nil Recorder (unit tests / early boot).
func (r *AIWorkloadReconciler) event(w *aiplatformv1alpha1.AIWorkload, eventtype, reason, msgFmt string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(w, eventtype, reason, msgFmt, args...)
}

// +kubebuilder:rbac:groups=ai-factory.suse.com,resources=aiworkloads,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=ai-factory.suse.com,resources=aiworkloads/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=ai-factory.suse.com,resources=aiworkloads/finalizers,verbs=update
// +kubebuilder:rbac:groups=ai-factory.suse.com,resources=settings,verbs=get;list;watch
// +kubebuilder:rbac:groups=fleet.cattle.io,resources=bundledeployments,verbs=get;list;watch
// get alone suffices: the client does not cache unstructured objects, so Fleet
// Cluster reads go straight to the API server. Caching them needs list;watch.
// +kubebuilder:rbac:groups=fleet.cattle.io,resources=clusters,verbs=get
// +kubebuilder:rbac:groups=ai-factory.suse.com,resources=blueprints,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=catalog.cattle.io,resources=clusterrepos,verbs=get;list;watch
// +kubebuilder:rbac:groups=fleet.cattle.io,resources=helmops,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=fleet.cattle.io,resources=bundles,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;patch;update;delete
// +kubebuilder:rbac:groups="",resources=services;configmaps;persistentvolumeclaims,verbs=get;list;delete
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;replicasets;daemonsets,verbs=get;list;delete
// +kubebuilder:rbac:groups=apps,resources=statefulsets;replicasets;daemonsets,verbs=patch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=create;get;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingressclasses,verbs=get;list
// +kubebuilder:rbac:groups=management.cattle.io,resources=nodes,verbs=list
// +kubebuilder:rbac:groups=management.cattle.io,resources=clusters,verbs=get
// +kubebuilder:rbac:groups=provisioning.cattle.io,resources=clusters,verbs=list
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=selfsubjectaccessreviews,verbs=create
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses;networkpolicies,verbs=get;delete
// +kubebuilder:rbac:groups=batch,resources=jobs;cronjobs,verbs=get;delete
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;delete
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;delete
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates;issuers,verbs=get;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;delete

func (r *AIWorkloadReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	l := log.FromContext(ctx)

	var w aiplatformv1alpha1.AIWorkload
	if err := r.Get(ctx, req.NamespacedName, &w); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !w.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, &w)
	}

	if !controllerutil.ContainsFinalizer(&w, aiWorkloadFinalizer) {
		controllerutil.AddFinalizer(&w, aiWorkloadFinalizer)
		return ctrl.Result{Requeue: true}, r.Update(ctx, &w)
	}

	if handled, err := r.handleTriggers(ctx, &w); err != nil {
		return ctrl.Result{}, err
	} else if handled {
		return ctrl.Result{Requeue: true}, nil
	}

	result, matrixCurrent, reconcileErr := r.reconcileStatus(ctx, &w)

	// Advance ObservedGeneration only when reconciliation reached a terminal
	// (non-requeue, non-error) state for this generation.
	if reconcileErr == nil && !result.Requeue && result.RequeueAfter == 0 {
		w.Status.ObservedGeneration = w.Generation
	}

	// Project any in-progress recovery operation onto status so its state
	// reaches the UI as part of the single persist below.
	r.projectOperation(&w)

	// Always persist status — even when reconcile failed or asked for a
	// requeue — so failure conditions/phase reach the UI instead of being
	// dropped by an early return.
	if err := r.Status().Update(ctx, &w); err != nil {
		// The object may have been deleted by reconcileGitOpsStatus (HelmOp gone path).
		if reconcileErr != nil {
			return ctrl.Result{}, reconcileErr
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if reconcileErr != nil {
		return ctrl.Result{}, reconcileErr
	}
	if result.Requeue || result.RequeueAfter > 0 {
		// Operations judge the component matrix, so only when this pass rebuilt it;
		// as on the clean pass, they run before pull-secret delivery. A refusal needs
		// no matrix: it fails an in-flight operation outright (see operationOutcome),
		// and the requeue it asks for (the CRDOutdated probe) carries on.
		if matrixCurrent || renderRefused(&w) {
			res, err := r.reconcileOperation(ctx, &w)
			if err != nil {
				return ctrl.Result{}, err
			}
			result = soonerRequeue(result, res)
		}
		res, err := r.reconcilePullSecretDeliveries(ctx, &w)
		if err != nil {
			return ctrl.Result{}, err
		}
		return soonerRequeue(result, res), nil
	}

	if res, err := r.reconcileOperation(ctx, &w); err != nil || res.RequeueAfter > 0 {
		return res, err
	}

	if res, err := r.reconcilePullSecretDeliveries(ctx, &w); err != nil || res.RequeueAfter > 0 {
		return res, err
	}

	l.Info("reconciled AIWorkload", "phase", w.Status.Phase)

	// Nothing watches pod/controller readiness for App/Helm workloads (the
	// operator only watches Helm release secrets), so poll to keep the phase
	// current as pods settle, crash, or recover. Placed after pull-secret
	// delivery and reconcileOperation so this requeue never short-circuits them.
	if w.Spec.DeployStrategy == aiplatformv1alpha1.AIWorkloadDeployHelm && w.Spec.Source.App != nil {
		return ctrl.Result{RequeueAfter: helmReadinessRequeue}, nil
	}
	return ctrl.Result{}, nil
}

// reconcilePullSecretDeliveries ships the workload's recorded pull secrets,
// requeueing while they have not settled.
func (r *AIWorkloadReconciler) reconcilePullSecretDeliveries(ctx context.Context, w *aiplatformv1alpha1.AIWorkload) (ctrl.Result, error) {
	if len(w.Status.PullSecretDeliveries) == 0 {
		return ctrl.Result{}, nil
	}
	settled, err := r.reconcileDeliveredPullSecrets(ctx, w)
	if err != nil || settled {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

// soonerRequeue returns whichever result requeues first; a zero Result never
// requeues, and Requeue without RequeueAfter means requeue immediately.
func soonerRequeue(a, b ctrl.Result) ctrl.Result {
	switch {
	case b.IsZero():
		return a
	case a.IsZero():
		return b
	case a.RequeueAfter == 0:
		return a
	case b.RequeueAfter == 0 || b.RequeueAfter < a.RequeueAfter:
		return b
	}
	return a
}

// reconcileStatus dispatches to the strategy-specific status reconciler. The bool reports
// whether this pass rebuilt the blueprint component matrix (always false for other sources).
func (r *AIWorkloadReconciler) reconcileStatus(ctx context.Context, w *aiplatformv1alpha1.AIWorkload) (ctrl.Result, bool, error) {
	if w.Spec.Source.SourceType == aiplatformv1alpha1.AIWorkloadSourceBlueprint {
		return r.reconcileBlueprintStatus(ctx, w)
	}
	// For App-sourced workloads, run the secret injector before the
	// strategy-specific status path. The injector only populates
	// Status.PullSecretDeliveries (per-namespace bucket);
	// reconcilePullSecretDeliveries drives the actual local-write +
	// downstream Fleet Bundle + SA-merge Job.
	if w.Spec.Source.SourceType == aiplatformv1alpha1.AIWorkloadSourceApp {
		if err := r.reconcileAppPullSecrets(ctx, w); err != nil {
			return ctrl.Result{}, false, err
		}
	}
	switch w.Spec.DeployStrategy {
	case aiplatformv1alpha1.AIWorkloadDeployHelm:
		return ctrl.Result{}, false, r.reconcileHelmStatus(ctx, w)
	case aiplatformv1alpha1.AIWorkloadDeployFleetBundle:
		return ctrl.Result{}, false, r.reconcileFleetStatus(ctx, w)
	case aiplatformv1alpha1.AIWorkloadDeployGitOps:
		return ctrl.Result{}, false, r.reconcileGitOpsStatus(ctx, w)
	}
	return ctrl.Result{}, false, nil
}

// ── Helm path ────────────────────────────────────────────────────────────────

func (r *AIWorkloadReconciler) reconcileHelmStatus(ctx context.Context, w *aiplatformv1alpha1.AIWorkload) error {
	if w.Spec.Source.App == nil {
		return nil
	}
	state, err := r.helmReleaseStatus(ctx, w.Spec.TargetNamespace, w.Spec.Source.App.Release)
	if err != nil {
		return err
	}
	if !state.exists {
		w.Status.Phase = aiplatformv1alpha1.AIWorkloadPhaseUnknown
		w.Status.ClusterStatuses = nil
		setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionUnknown,
			"ReleaseNotFound", "No Helm release found for this workload yet", w.Generation)
		return nil
	}

	// The newest release revision's own status label closes the gap a controller
	// scan alone leaves open: a Helm install that failed outright can leave no
	// workload controllers at all, which the scan would read as "nothing
	// not-ready" and report Running. Trust Helm's own verdict first.
	switch {
	case strings.HasPrefix(state.status, "pending"):
		w.Status.Phase = aiplatformv1alpha1.AIWorkloadPhasePending
		setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionFalse,
			"ReleasePending", "Helm release operation in progress", w.Generation)
		return nil
	case state.status == "failed":
		w.Status.Phase = aiplatformv1alpha1.AIWorkloadPhaseDegraded
		setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionFalse,
			"ReleaseFailed", "Helm release install or upgrade failed", w.Generation)
		return nil
	}

	// A deployed release only means Helm applied the manifest; inspect the pods so
	// a workload that cannot actually start (e.g. a NIM pod that will not fit in
	// GPU memory) is reported Degraded rather than Running.
	controllers, err := r.helmManagedControllers(ctx, w.Spec.TargetNamespace, w.Spec.Source.App.Release)
	if err != nil {
		return err
	}
	phase, reason, msg, err := r.classifyHelmPhase(ctx, w.Spec.TargetNamespace, controllers)
	if err != nil {
		return err
	}
	w.Status.Phase = phase
	condStatus := metav1.ConditionFalse
	if phase == aiplatformv1alpha1.AIWorkloadPhaseRunning {
		condStatus = metav1.ConditionTrue
	}
	setCondition(&w.Status.Conditions, conditionTypeReady, condStatus, reason, truncateForCondition(msg), w.Generation)
	return nil
}

// helmReleaseState is the existence and newest-revision status of a Helm release,
// read from its release secrets' labels.
type helmReleaseState struct {
	exists bool
	// status is the Helm release status label of the highest-versioned release
	// secret: deployed, failed, pending-install, pending-upgrade, superseded, …
	// Empty when no secret carries a parseable version/status label.
	status string
}

// helmReleaseStatus reports whether a Helm release exists and the status of its
// newest revision. Helm records each revision as a Secret labelled owner=helm,
// name=<release>, version=<n>, status=<state>; the highest version is the current
// revision.
func (r *AIWorkloadReconciler) helmReleaseStatus(ctx context.Context, namespace, releaseName string) (helmReleaseState, error) {
	var list corev1.SecretList
	if err := r.List(ctx, &list,
		client.InNamespace(namespace),
		client.MatchingLabels{"owner": "helm", "name": releaseName},
	); err != nil {
		return helmReleaseState{}, err
	}
	if len(list.Items) == 0 {
		return helmReleaseState{}, nil
	}
	newest := -1
	status := ""
	for i := range list.Items {
		v, err := strconv.Atoi(list.Items[i].Labels["version"])
		if err != nil {
			continue
		}
		if v > newest {
			newest = v
			status = list.Items[i].Labels["status"]
		}
	}
	return helmReleaseState{exists: true, status: status}, nil
}

// AppUninstaller executes Helm cleanup using an explicitly configured service
// identity. No Rancher user token is available to this interface.
type AppUninstaller interface {
	Uninstall(ctx context.Context, namespace, releaseName, chartName string) error
}

func (r *AIWorkloadReconciler) handleHelmRelease(ctx context.Context, w *aiplatformv1alpha1.AIWorkload) (bool, ctrl.Result, error) {
	if len(w.Spec.TargetClusters) > 1 {
		r.setUninstallCondition(ctx, w, reasonAwaitingUninstall, "Direct Helm cleanup requires exactly one target cluster; refusing ambiguous release deletion.")
		return false, ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	// Direct Helm on downstream clusters remains a caller-session operation in
	// Rancher Apps. Never look up or delete a same-named release in local.
	if !targetsLocalCluster(w) {
		if id := w.ExternalHelmCleanupID(); id != "" && w.Annotations[aiplatformv1alpha1.ExternalHelmCleanupAnnotation] == id {
			return true, ctrl.Result{}, nil
		}
		r.setUninstallCondition(ctx, w, reasonAwaitingUninstall, "Direct Helm cleanup on a downstream cluster requires the caller's Rancher session. Uninstall through the AI Factory UI, or remove the release in its target cluster and acknowledge external cleanup. The finalizer is retained.")
		return false, ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	ns, release := w.Spec.TargetNamespace, w.Spec.Source.App.Release
	state, err := r.helmReleaseStatus(ctx, ns, release)
	if err != nil {
		return false, ctrl.Result{}, err
	}
	if !state.exists {
		return true, ctrl.Result{}, nil
	}
	if r.Uninstaller == nil {
		r.setUninstallCondition(ctx, w, reasonAwaitingUninstall, "Helm service-identity uninstaller is unavailable; release retained.")
		return false, ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	if err := r.Uninstaller.Uninstall(ctx, ns, release, w.Spec.Source.App.ChartName); err != nil {
		if stderrors.Is(err, helm.ErrUninstallBusy) {
			r.setUninstallCondition(ctx, w, reasonAwaitingUninstall, "Waiting for an available local Helm uninstall or for this release's current uninstall to finish.")
			return false, ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		r.setUninstallCondition(ctx, w, "UninstallFailed", truncateForCondition(err.Error()))
		return false, ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	r.setUninstallCondition(ctx, w, reasonUninstalling, "Helm uninstall requested using the operator ServiceAccount; waiting for cleanup.")
	return false, ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

// setUninstallCondition surfaces the deletion-path state on the terminating CR
// (Ready=False with a deletion-specific reason) so a workload stuck waiting on an
// uninstall is visible in `kubectl get`/the UI, not only in the operator log. It
// skips the write when the condition already carries the same reason, so a
// waiting workload does not emit a status update on every reconcile.
func (r *AIWorkloadReconciler) setUninstallCondition(ctx context.Context, w *aiplatformv1alpha1.AIWorkload, reason, message string) {
	if c := meta.FindStatusCondition(w.Status.Conditions, conditionTypeReady); c != nil &&
		c.Status == metav1.ConditionFalse && c.Reason == reason && c.Message == truncateForCondition(message) {
		return
	}
	setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionFalse, reason, truncateForCondition(message), w.Generation)
	if err := r.Status().Update(ctx, w); err != nil {
		log.FromContext(ctx).Error(err, "failed to update AIWorkload uninstall status condition")
	}
}

// ── FleetBundle / GitOps path ─────────────────────────────────────────────────

// reconcileFleetStatus handles the FleetBundle strategy reconcile loop.
func (r *AIWorkloadReconciler) reconcileFleetStatus(ctx context.Context, w *aiplatformv1alpha1.AIWorkload) error {
	if len(w.Spec.FleetBundleNames) == 0 {
		return nil
	}
	ho, err := r.getHelmOp(ctx, w.Spec.FleetBundleNames[0])
	if err != nil {
		return err
	}
	if ho == nil {
		w.Status.Phase = aiplatformv1alpha1.AIWorkloadPhaseUnknown
		w.Status.ClusterStatuses = nil
		return nil
	}
	return r.mirrorFleetStatus(ctx, w)
}

// deleteHelmOp deletes the HelmOp from whichever fleet workspace namespace it lives in.
// It attempts every namespace and joins any non-NotFound errors, so a failure in one
// namespace does not skip cleanup in the others.
// deleteHelmOpIn deletes a single HelmOp identified by (namespace, name). Use this for stale-item
// cleanup, where deleting the same name from the OTHER fleet namespace would tear down a still-
// desired deployment (a mixed workload shares one bundle name across fleet-local/fleet-default).
func (r *AIWorkloadReconciler) deleteHelmOpIn(ctx context.Context, ns, name string) error {
	ho := &unstructured.Unstructured{}
	ho.SetGroupVersionKind(helmOpGVK)
	ho.SetName(name)
	ho.SetNamespace(ns)
	if err := r.Delete(ctx, ho); err != nil && !errors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("delete HelmOp %s/%s: %w", ns, name, err)
	}
	return nil
}

func (r *AIWorkloadReconciler) deleteHelmOp(ctx context.Context, name string) error {
	var errs []error
	for _, ns := range fleetNamespaces {
		if err := r.deleteHelmOpIn(ctx, ns, name); err != nil {
			errs = append(errs, err)
		}
	}
	return stderrors.Join(errs...)
}

// deleteBundle deletes the Fleet Bundle the HelmOp generated (it shares the HelmOp's
// name). Fleet links this Bundle to its HelmOp only by a label — there is no
// ownerReference — so deleting the HelmOp does not garbage-collect it, and Fleet's
// own cleanup is racy. We delete the Bundle directly so teardown is deterministic;
// the Bundle's finalizer then prunes the BundleDeployment and deployed resources.
// deleteBundleIn deletes a single Fleet Bundle identified by (namespace, name). See deleteHelmOpIn
// for why stale-item cleanup must be namespace-scoped rather than deleting from both namespaces.
func (r *AIWorkloadReconciler) deleteBundleIn(ctx context.Context, ns, name string) error {
	b := &unstructured.Unstructured{}
	b.SetGroupVersionKind(bundleGVK)
	b.SetName(name)
	b.SetNamespace(ns)
	if err := r.Delete(ctx, b); err != nil && !errors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("delete Bundle %s/%s: %w", ns, name, err)
	}
	return nil
}

func (r *AIWorkloadReconciler) deleteBundle(ctx context.Context, name string) error {
	var errs []error
	for _, ns := range fleetNamespaces {
		if err := r.deleteBundleIn(ctx, ns, name); err != nil {
			errs = append(errs, err)
		}
	}
	return stderrors.Join(errs...)
}

func (r *AIWorkloadReconciler) mirrorFleetStatus(ctx context.Context, w *aiplatformv1alpha1.AIWorkload) error {
	bdList := &unstructured.UnstructuredList{}
	bdList.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "fleet.cattle.io", Version: "v1alpha1", Kind: "BundleDeploymentList",
	})
	// App-sourced workloads always have exactly one bundle; Blueprint workloads use buildComponentMatrix + aggregateClusterStatuses.
	if err := r.List(ctx, bdList, client.MatchingLabels{
		"fleet.cattle.io/bundle-name": w.Spec.FleetBundleNames[0],
	}); err != nil {
		return err
	}

	statuses := make([]aiplatformv1alpha1.AIWorkloadClusterStatus, 0, len(bdList.Items))
	resolvedClusters := map[string]string{}
	for _, bd := range bdList.Items {
		clusterID, err := r.bundleDeploymentClusterID(ctx, &bd, resolvedClusters)
		if err != nil {
			return err
		}
		if clusterID == "" {
			continue
		}
		state, _, _ := unstructured.NestedString(bd.Object, "status", "display", "state")
		message, _, _ := unstructured.NestedString(bd.Object, "status", "display", "message")

		phase := fleetStateToClusterPhase(state)
		if phase == aiplatformv1alpha1.AIWorkloadClusterPhaseRunning {
			message = ""
		}
		statuses = append(statuses, aiplatformv1alpha1.AIWorkloadClusterStatus{
			ClusterID: clusterID,
			Phase:     phase,
			Message:   message,
		})
	}

	w.Status.ClusterStatuses = statuses
	w.Status.Phase = guardPhaseTransition(derivePhase(statuses), w.Status.Phase, w.CreationTimestamp.Time)
	return nil
}

// allWorkloadBundleNames returns all Fleet bundle names associated with this workload:
// the statically recorded names in w.Spec.FleetBundleNames, combined with any
// HelmOp or Bundle objects currently stamped with the workload's UID label.
// This ensures that when a blueprint version changes component chart names,
// deleting the workload still cleans up bundles from both old and new versions.
func (r *AIWorkloadReconciler) allWorkloadBundleNames(ctx context.Context, w *aiplatformv1alpha1.AIWorkload) ([]string, error) {
	names := make(map[string]struct{})
	for _, name := range w.Spec.FleetBundleNames {
		if name != "" {
			names[name] = struct{}{}
		}
	}
	if string(w.UID) != "" {
		for _, ns := range fleetNamespaces {
			for _, kind := range []string{"HelmOpList", "BundleList"} {
				list := &unstructured.UnstructuredList{}
				list.SetGroupVersionKind(schema.GroupVersionKind{Group: "fleet.cattle.io", Version: "v1alpha1", Kind: kind})
				if err := r.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{workloadUIDLabel: string(w.UID)}); err != nil {
					if meta.IsNoMatchError(err) {
						continue
					}
					if errors.IsForbidden(err) {
						log.FromContext(ctx).Error(err, "forbidden listing Fleet objects by workload UID label in restricted namespace, continuing with recorded names",
							"namespace", ns, "kind", kind, "workload", w.Name)
						continue
					}
					return nil, err
				}
				for _, item := range list.Items {
					if n := item.GetName(); n != "" {
						names[n] = struct{}{}
					}
				}
			}
		}
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// ── Finalizer / deletion ──────────────────────────────────────────────────────

func (r *AIWorkloadReconciler) handleDeletion(ctx context.Context, w *aiplatformv1alpha1.AIWorkload) (ctrl.Result, error) {
	l := log.FromContext(ctx)

	switch w.Spec.DeployStrategy {
	case "", aiplatformv1alpha1.AIWorkloadDeployHelm:
		if w.Spec.Source.App != nil {
			done, res, err := r.handleHelmRelease(ctx, w)
			if !done {
				// Keep the finalizer: the Helm release still exists. Removing it
				// now is exactly the bug that orphaned the release in "uninstalling".
				return res, err
			}
		}
	case aiplatformv1alpha1.AIWorkloadDeployFleetBundle:
		if res, stop, err := r.releaseBeforeDelete(ctx, w); stop {
			return res, err
		}
		names, err := r.allWorkloadBundleNames(ctx, w)
		if err != nil {
			l.Error(err, "failed to discover Fleet bundles for deletion — keeping finalizer, will retry")
			return ctrl.Result{}, err
		}
		for _, name := range names {
			// Delete the HelmOp first so Fleet does not re-create the Bundle,
			// then delete the Bundle directly (Fleet links them by label only —
			// no ownerReference — so Fleet's own cleanup is unreliable).
			//
			// Keep the finalizer and retry (return the error) if either delete
			// fails: removing it now would leave the Bundle and its deployed
			// resources orphaned forever, which is the exact failure this fix
			// targets. Only delete the Bundle once the HelmOp delete has
			// succeeded — otherwise a still-live HelmOp could be reconciled and
			// re-generate the Bundle.
			if err := r.deleteHelmOp(ctx, name); err != nil {
				l.Error(err, "HelmOp delete failed — keeping finalizer, will retry", "name", name)
				return ctrl.Result{}, err
			}
			if err := r.deleteBundle(ctx, name); err != nil {
				l.Error(err, "Fleet Bundle delete failed — keeping finalizer, will retry", "name", name)
				return ctrl.Result{}, err
			}
		}
	case aiplatformv1alpha1.AIWorkloadDeployGitOps:
		// Delete only the git file — it is the source of truth. Fleet's GitRepo
		// controller then removes the generated HelmOp and Bundle. Do NOT delete
		// the Bundle directly here (as the FleetBundle case does): the git state
		// still references it, so Fleet would race to re-create it.
		if res, stop, err := r.releaseBeforeDelete(ctx, w); stop {
			return res, err
		}
		// Discovery also finds bundles of components a version change added
		// or renamed, in case the workload is deleted before
		// syncFleetBundleNames recorded them.
		names, err := r.allWorkloadBundleNames(ctx, w)
		if err != nil {
			l.Error(err, "failed to discover Fleet bundles for deletion — keeping finalizer, will retry")
			return ctrl.Result{}, err
		}
		for _, name := range names {
			if err := r.deleteGitFileByName(ctx, w, name); err != nil {
				l.Error(err, "git file deletion failed — proceeding with finalizer removal", "name", name)
			}
		}
	}

	if err := r.cleanupPullSecretBundles(ctx, w); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.pruneLocalSAImagePullSecrets(ctx, w); err != nil {
		return ctrl.Result{}, err
	}

	controllerutil.RemoveFinalizer(w, aiWorkloadFinalizer)
	return ctrl.Result{}, r.Update(ctx, w)
}

// ── Phase derivation ──────────────────────────────────────────────────────────

// fleetStateToClusterPhase maps a Fleet BundleDeployment display state to our cluster phase.
// "Modified" means drift (e.g. a completed Job was cleaned up) — the workload is still running.
// Only "ErrApplied" is a true deployment failure.
func fleetStateToClusterPhase(state string) aiplatformv1alpha1.AIWorkloadClusterPhase {
	switch state {
	case "Ready", "Modified":
		return aiplatformv1alpha1.AIWorkloadClusterPhaseRunning
	case "ErrApplied":
		return aiplatformv1alpha1.AIWorkloadClusterPhaseFailed
	default:
		// Transient states (Pending, Progressing, WaitApplied, NotReady, "") — not yet failed.
		return aiplatformv1alpha1.AIWorkloadClusterPhasePending
	}
}

func derivePhase(statuses []aiplatformv1alpha1.AIWorkloadClusterStatus) aiplatformv1alpha1.AIWorkloadPhase {
	if len(statuses) == 0 {
		return aiplatformv1alpha1.AIWorkloadPhasePending
	}
	running, pending, failed := 0, 0, 0
	for _, s := range statuses {
		switch s.Phase {
		case aiplatformv1alpha1.AIWorkloadClusterPhaseRunning:
			running++
		case aiplatformv1alpha1.AIWorkloadClusterPhaseFailed:
			failed++
		default:
			pending++
		}
	}
	switch {
	case failed == 0 && pending == 0:
		return aiplatformv1alpha1.AIWorkloadPhaseRunning
	case failed == 0 && running == 0:
		// Nothing deployed yet — all clusters still in startup window.
		return aiplatformv1alpha1.AIWorkloadPhasePending
	case running == 0 && pending == 0:
		return aiplatformv1alpha1.AIWorkloadPhaseFailed
	default:
		// Covers running+pending (partially deployed), running+failed, and
		// pending+failed (no running). All surface as Degraded so the user
		// inspects per-cluster status.
		return aiplatformv1alpha1.AIWorkloadPhaseDegraded
	}
}

const initialDeployGracePeriod = 5 * time.Minute

// guardPhaseTransition prevents a workload from jumping directly to Failed
// when it has never reached Running. Transient Fleet errors during initial
// deployment would otherwise flash a "Failed" badge for a few seconds.
// After initialDeployGracePeriod the suppression expires so genuine failures
// are not hidden indefinitely.
func guardPhaseTransition(derived, current aiplatformv1alpha1.AIWorkloadPhase, createdAt time.Time) aiplatformv1alpha1.AIWorkloadPhase {
	if derived == aiplatformv1alpha1.AIWorkloadPhaseFailed {
		switch current {
		case aiplatformv1alpha1.AIWorkloadPhaseRunning, aiplatformv1alpha1.AIWorkloadPhaseDegraded, aiplatformv1alpha1.AIWorkloadPhaseFailed:
		default:
			if time.Since(createdAt) < initialDeployGracePeriod {
				return aiplatformv1alpha1.AIWorkloadPhasePending
			}
		}
	}
	return derived
}

// ── Watch mappers ─────────────────────────────────────────────────────────────

func (r *AIWorkloadReconciler) bundleDeploymentToAIWorkloads(ctx context.Context, obj client.Object) []reconcile.Request {
	bundleName := obj.GetLabels()["fleet.cattle.io/bundle-name"]
	if bundleName == "" {
		return nil
	}
	return r.workloadsWithFleetBundle(ctx, bundleName)
}

func (r *AIWorkloadReconciler) helmOpToAIWorkloads(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.workloadsWithFleetBundle(ctx, obj.GetName())
}

// bundleToAIWorkloads maps a Fleet Bundle to its owning AIWorkload — first by the workload-uid
// label (set on the generating HelmOp and copied by Fleet onto the Bundle), then by the
// bundle-name → FleetBundleNames lookup as a fallback for pre-labeled bundles.
func (r *AIWorkloadReconciler) bundleToAIWorkloads(ctx context.Context, obj client.Object) []reconcile.Request {
	if uid := obj.GetLabels()[workloadUIDLabel]; uid != "" {
		var list aiplatformv1alpha1.AIWorkloadList
		if err := r.List(ctx, &list); err == nil {
			for i := range list.Items {
				if string(list.Items[i].UID) == uid {
					return []reconcile.Request{{NamespacedName: types.NamespacedName{
						Name: list.Items[i].Name, Namespace: list.Items[i].Namespace}}}
				}
			}
		}
	}
	return r.workloadsWithFleetBundle(ctx, obj.GetName())
}

func (r *AIWorkloadReconciler) workloadsWithFleetBundle(ctx context.Context, bundleName string) []reconcile.Request {
	var list aiplatformv1alpha1.AIWorkloadList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for _, w := range list.Items {
		for _, name := range w.Spec.FleetBundleNames {
			if name == bundleName {
				reqs = append(reqs, reconcile.Request{
					NamespacedName: types.NamespacedName{Name: w.Name, Namespace: w.Namespace},
				})
				break
			}
		}
	}
	return reqs
}

func (r *AIWorkloadReconciler) helmSecretToAIWorkloads(ctx context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	if labels["owner"] != "helm" {
		return nil
	}
	releaseName := labels["name"]
	if releaseName == "" {
		return nil
	}
	namespace := obj.GetNamespace()

	var list aiplatformv1alpha1.AIWorkloadList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for _, w := range list.Items {
		if w.Spec.DeployStrategy == aiplatformv1alpha1.AIWorkloadDeployHelm &&
			w.Spec.Source.App != nil &&
			w.Spec.Source.App.Release == releaseName &&
			w.Spec.TargetNamespace == namespace {
			reqs = append(reqs, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: w.Name, Namespace: w.Namespace},
			})
		}
	}
	return reqs
}

// credentialSecretToAIWorkloads re-enqueues every AIWorkload when a well-known
// registry credential secret (application-collection / nvidia-registry /
// suse-registry, including their aliases) in the operator namespace changes.
// The operator derives dockerconfigjson pull secrets (suse-ai-pull-combined,
// ngc-secret, ngc-api) from those source credentials and delivers them per
// workload (local SA-merge + downstream Fleet bundles); a key rotation must
// rebuild and re-deliver them. Without this, the SettingsReconciler refreshes
// the basic-auth ClusterRepo mirrors but the delivered pull secrets keep the
// old credentials. Enqueuing all workloads is safe — delivery is idempotent SSA.
func (r *AIWorkloadReconciler) credentialSecretToAIWorkloads(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetNamespace() != r.OperatorNamespace {
		return nil
	}
	if !credentials.IsWellKnownSecret(obj.GetName()) {
		return nil
	}
	return r.allAIWorkloadRequests(ctx)
}

// settingsToAIWorkloads re-enqueues every blueprint-sourced AIWorkload when
// relevant Settings changes. Fleet changes can move the GitOps output to a new
// private repository. Only Blueprint workloads consume this path.
func (r *AIWorkloadReconciler) settingsToAIWorkloads(ctx context.Context, _ client.Object) []reconcile.Request {
	return r.blueprintAIWorkloadRequests(ctx)
}

// blueprintDependencyToAIWorkloads requeues Blueprint-sourced workloads when
// a Blueprint or backing ClusterRepo changes. ClusterRepo resolution happens
// during every reconcile, so an administrator can move a stable repository
// name to a private endpoint without modifying the Blueprint.
func (r *AIWorkloadReconciler) blueprintDependencyToAIWorkloads(ctx context.Context, _ client.Object) []reconcile.Request {
	return r.blueprintAIWorkloadRequests(ctx)
}

// clusterRepoToAIWorkloads requeues every workload whose chart is resolved
// through a ClusterRepo. Blueprint workloads must rebuild their deployment
// resource; App workloads must at least refresh the registry credentials that
// the operator delivers to their target clusters.
func (r *AIWorkloadReconciler) clusterRepoToAIWorkloads(ctx context.Context, _ client.Object) []reconcile.Request {
	var list aiplatformv1alpha1.AIWorkloadList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		if list.Items[i].Spec.Source.Blueprint == nil && list.Items[i].Spec.Source.App == nil {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}
	return reqs
}

func (r *AIWorkloadReconciler) blueprintAIWorkloadRequests(ctx context.Context) []reconcile.Request {
	var list aiplatformv1alpha1.AIWorkloadList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		if list.Items[i].Spec.Source.Blueprint == nil {
			continue
		}
		reqs = append(reqs, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: list.Items[i].Name, Namespace: list.Items[i].Namespace},
		})
	}
	return reqs
}

func (r *AIWorkloadReconciler) allAIWorkloadRequests(ctx context.Context) []reconcile.Request {
	var list aiplatformv1alpha1.AIWorkloadList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: list.Items[i].Name, Namespace: list.Items[i].Namespace},
		})
	}
	return reqs
}

// ── Manager setup ─────────────────────────────────────────────────────────────

func (r *AIWorkloadReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Wire the uncached reader here rather than leaving it to the caller, so the
	// controllerReader() fallback to the cached Client can only ever be hit by a
	// hand-built reconciler in a test. In a running operator that fallback would
	// silently start cluster-wide informers for every Deployment/StatefulSet/
	// DaemonSet (and need `watch` RBAC) — exactly what reading through APIReader
	// exists to avoid. Left untouched when the caller supplied one (a test seam).
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}

	bd := &unstructured.Unstructured{}
	bd.SetGroupVersionKind(bundleDeploymentGVK)

	bundle := &unstructured.Unstructured{}
	bundle.SetGroupVersionKind(bundleGVK)

	helmOp := &unstructured.Unstructured{}
	helmOp.SetGroupVersionKind(helmOpGVK)

	clusterRepo := &unstructured.Unstructured{}
	clusterRepo.SetGroupVersionKind(clusterRepoGVK)

	isHelmSecret := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetLabels()["owner"] == "helm"
	})

	// A rotation of a well-known registry credential secret in the operator
	// namespace must re-deliver the dockerconfigjson pull secrets the operator
	// derives from it (suse-ai-pull-combined, ngc-secret, ngc-api), which only
	// happens on an AIWorkload reconcile. Mirrors the SettingsReconciler's
	// secret watch, which keeps the basic-auth ClusterRepo mirrors in lockstep
	// on the same rotation.
	isCredentialSecret := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetNamespace() == r.OperatorNamespace && credentials.IsWellKnownSecret(obj.GetName())
	})

	// Ignore unrelated Settings/status writes; Fleet config changes the publication destination.
	blueprintSettingsChanged := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldS, ok1 := e.ObjectOld.(*aiplatformv1alpha1.Settings)
			newS, ok2 := e.ObjectNew.(*aiplatformv1alpha1.Settings)
			if !ok1 || !ok2 {
				return true
			}
			return !reflect.DeepEqual(oldS.Spec.Fleet, newS.Spec.Fleet)
		},
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}

	// ClusterRepo generation changes cover endpoint/auth/source edits. Git-backed
	// repositories additionally publish the indexed revision in status.commit;
	// that revision participates in the embedded Bundle fingerprint, so it must
	// also trigger reconciliation even though it does not change generation.
	clusterRepoChanged := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
				return true
			}
			oldRepo, oldOK := e.ObjectOld.(*unstructured.Unstructured)
			newRepo, newOK := e.ObjectNew.(*unstructured.Unstructured)
			if !oldOK || !newOK {
				return true
			}
			oldCommit, _, _ := unstructured.NestedString(oldRepo.Object, "status", "commit")
			newCommit, _, _ := unstructured.NestedString(newRepo.Object, "status", "commit")
			return oldCommit != newCommit
		},
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}

	dependencyChanged := predicate.GenerationChangedPredicate{}

	// Keep a worker available for other workloads even when all local Helm
	// uninstall slots are waiting on hooks or foreground deletion.
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: helm.MaxConcurrentUninstalls + 1}).
		For(&aiplatformv1alpha1.AIWorkload{}).
		Watches(bd, handler.EnqueueRequestsFromMapFunc(r.bundleDeploymentToAIWorkloads)).
		Watches(helmOp, handler.EnqueueRequestsFromMapFunc(r.helmOpToAIWorkloads)).
		Watches(bundle, handler.EnqueueRequestsFromMapFunc(r.bundleToAIWorkloads)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.helmSecretToAIWorkloads),
			builder.WithPredicates(isHelmSecret)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.credentialSecretToAIWorkloads),
			builder.WithPredicates(isCredentialSecret)).
		Watches(&aiplatformv1alpha1.Settings{}, handler.EnqueueRequestsFromMapFunc(r.settingsToAIWorkloads),
			builder.WithPredicates(blueprintSettingsChanged)).
		Watches(&aiplatformv1alpha1.Blueprint{}, handler.EnqueueRequestsFromMapFunc(r.blueprintDependencyToAIWorkloads),
			builder.WithPredicates(dependencyChanged)).
		Watches(clusterRepo, handler.EnqueueRequestsFromMapFunc(r.clusterRepoToAIWorkloads),
			builder.WithPredicates(clusterRepoChanged)).
		Complete(r)
}

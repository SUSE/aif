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
	"encoding/base64"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"hash/fnv"
	"path"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	gogithttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
	"github.com/SUSE/aif-operator/internal/autovalues"
	"github.com/SUSE/aif-operator/internal/blueprintdeps"
	"github.com/SUSE/aif-operator/internal/blueprintpolicy"
	"github.com/SUSE/aif-operator/internal/builtinchart"
	"github.com/SUSE/aif-operator/internal/cluster"
	"github.com/SUSE/aif-operator/internal/credentials"
	igit "github.com/SUSE/aif-operator/internal/git"
	"github.com/SUSE/aif-operator/internal/infra/rancher"
	"github.com/SUSE/aif-operator/internal/kustomizeoverlay"
	"github.com/SUSE/aif-operator/internal/naming"
	"github.com/SUSE/aif-operator/internal/registryurl"
)

var clusterRepoGVK = schema.GroupVersionKind{Group: "catalog.cattle.io", Version: "v1", Kind: "ClusterRepo"}

// repoKind classifies how a Rancher ClusterRepo serves its charts.
type repoKind string

const (
	repoKindHTTP repoKind = "http"
	repoKindOCI  repoKind = "oci"
	repoKindGit  repoKind = "git"
	// repoKindBuiltin is the operator's own charts (internal/builtinchart): no ClusterRepo behind it.
	repoKindBuiltin repoKind = "builtin"
)

type clusterRepoInfo struct {
	Name           string   // ClusterRepo metadata.name
	Kind           repoKind // how the repo serves charts (http/oci/git)
	URL            string   // http/oci repos only
	GitRepo        string   // git repos only
	GitBranch      string   // git repos only
	Commit         string   // git repos only: status.commit, the indexed revision
	ClientSecret   string   // name of the basic-auth secret; empty if unauthenticated
	ClientSecretNS string   // namespace of the basic-auth secret (typically cattle-system)
	Custom         bool     // repo carries the custom-repo marker label (admin-defined ClusterRepo)
	// TLS settings for talking to the repo directly: downloading an http/oci
	// chart to embed (see fetchChartArchive) or cloning a git overlay.
	CABundle              []byte // decoded PEM from spec.caBundle; nil when unset
	InsecureSkipTLSVerify bool   // spec.insecureSkipTLSVerify
	InsecurePlainHTTP     bool   // spec.insecurePlainHttp (oci only)
}

// reconcileBlueprintStatus handles blueprint-sourced AIWorkloads. The bool reports whether
// this pass rebuilt Status.ComponentStatuses for the current render.
func (r *AIWorkloadReconciler) reconcileBlueprintStatus(ctx context.Context, w *aiplatformv1alpha1.AIWorkload) (ctrl.Result, bool, error) {
	src := w.Spec.Source.Blueprint
	if src == nil {
		return ctrl.Result{}, false, nil
	}

	// Step 1: verify Blueprint CR exists.
	crName := naming.BlueprintCRName(src.Name, src.Version)
	var bp aiplatformv1alpha1.Blueprint
	if err := r.Get(ctx, types.NamespacedName{Name: crName}, &bp); err != nil {
		if errors.IsNotFound(err) {
			setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionFalse, "BlueprintNotFound",
				fmt.Sprintf("Blueprint %q was not found.", crName), w.Generation)
			w.Status.Phase = guardPhaseTransition(aiplatformv1alpha1.AIWorkloadPhaseFailed, w.Status.Phase, w.CreationTimestamp.Time)
			return ctrl.Result{}, false, nil
		}
		return ctrl.Result{}, false, err
	}

	if reason, msg, err := r.blueprintPolicyViolation(ctx, w, &bp); err != nil {
		return ctrl.Result{}, false, err
	} else if reason != "" {
		r.refuseRender(w, reason, msg)
		return ctrl.Result{}, false, nil
	}

	if err := validateDependsOn(&bp); err != nil {
		setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionFalse, "InvalidDependsOn", err.Error(), w.Generation)
		w.Status.Phase = guardPhaseTransition(aiplatformv1alpha1.AIWorkloadPhaseFailed, w.Status.Phase, w.CreationTimestamp.Time)
		return ctrl.Result{}, false, nil
	}
	// Apply install-time dependsOn overrides to this reconcile's in-memory copy of
	// the Blueprint (never written back), so every render path below sees the
	// effective order unchanged. Overrides made stale by a Blueprint upgrade are
	// adjusted, not fatal; the notes surface in the DependencyExcluded condition.
	var dependsOnNotes []string
	bp.Spec.Components, dependsOnNotes = blueprintdeps.Apply(bp.Spec.Components, w.Spec.ComponentValues)

	// Pin automatic values (domain, ingress class) and persist the pins before
	// anything renders, so every later render and upgrade reuses them.
	if changed, err := r.pinAutoValues(ctx, w, bp.Spec.Components); err != nil {
		var ave *autoValueError
		if !stderrors.As(err, &ave) {
			return ctrl.Result{}, false, err
		}
		if ave.Pending {
			markAutoValuePending(w, ave.Message, ave.ClusterID)
			return ctrl.Result{RequeueAfter: 15 * time.Second}, false, nil
		}
		setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionFalse, ave.Reason, ave.Message, w.Generation)
		w.Status.Phase = refusedPhase(w)
		return ctrl.Result{RequeueAfter: time.Minute}, false, nil
	} else if changed {
		if err := r.Status().Update(ctx, w); err != nil {
			return ctrl.Result{}, false, err
		}
		return ctrl.Result{Requeue: true}, false, nil
	}
	// Values pinned at install are locked; the API rejects changing them, and
	// this catches edits that bypass it (kubectl, GitOps).
	if msg, err := lockedValueChanges(w, bp.Spec.Components); err != nil {
		return ctrl.Result{}, false, err
	} else if msg != "" {
		r.refuseRender(w, reasonLockedValueChanged, msg)
		return ctrl.Result{}, false, nil
	}

	// Step 2: populate FleetBundleNames from components on first reconcile.
	if len(w.Spec.FleetBundleNames) == 0 {
		names := make([]string, 0, len(bp.Spec.Components))
		for _, c := range bp.Spec.Components {
			name := naming.TruncateDNS1123Label(w.Name+"-"+naming.Slugify(c.ChartName), 63)
			names = append(names, name)
		}
		w.Spec.FleetBundleNames = names
		if err := r.Update(ctx, w); err != nil {
			return ctrl.Result{}, false, err
		}
		return ctrl.Result{Requeue: true}, false, nil
	}
	// Label objects an earlier release left unlabelled before a kind switch
	// checks ownership (GitOps republishes them labelled instead); cleanup
	// reuses the result.
	legacyBundles, err := r.backfillOwnerLabels(ctx, w)
	if err != nil {
		return ctrl.Result{}, false, err
	}

	// Step 3: ensure HelmOps or git files exist for each component bundle.
	// The bundle name is a pure function of (workload, component chart name) — computed here and
	// by desiredHelmOpKeys/cleanup/certification alike — so a version change that adds, removes,
	// renames, or reorders components never desynchronizes the render names from the desired set
	// (the stale FleetBundleNames[i] index is intentionally NOT used for rendering).
	enabledComponents := filterEnabledComponents(w, bp.Spec.Components)

	expectedDigests := map[string]string{}
	// Components still changing render kind (see observeKindSwitch); the rest of
	// the workload keeps reconciling meanwhile.
	var switching []string
	// Components waiting for their dependencies to be certified (see pendingDependencies).
	var held []heldComponent
	for _, c := range blueprintdeps.TopoOrder(enabledComponents) {
		pending, err := r.pendingDependencies(ctx, w, c, expectedDigests)
		if err != nil {
			return ctrl.Result{}, false, err
		}
		if len(pending) > 0 {
			held = append(held, heldComponent{name: c.ChartName, pending: pending})
			continue
		}
		var digest string
		switch w.Spec.DeployStrategy {
		case aiplatformv1alpha1.AIWorkloadDeployFleetBundle:
			digest, err = r.ensureBlueprintHelmOp(ctx, w, c, blueprintBundleName(w.Name, c.ChartName))
		case aiplatformv1alpha1.AIWorkloadDeployGitOps:
			digest, err = r.ensureBlueprintGitFile(ctx, w, c, blueprintBundleName(w.Name, c.ChartName))
		}
		if err != nil {
			var switchErr *componentSwitchingError
			if stderrors.As(err, &switchErr) {
				// Adding or removing a Kustomize overlay moves a component between
				// a HelmOp and an embedded-chart Bundle, which hands the release
				// over without uninstalling it (see observeKindSwitch). Each step
				// waits on Fleet, which may take long (an offline cluster), so
				// record it and carry on with the other components.
				switching = append(switching, switchErr.Error())
				continue
			}
			if stderrors.Is(err, errMinimumSafeVersionPruned) {
				r.refuseRender(w, reasonCRDOutdated, minimumSafeVersionPrunedMessage)
				return ctrl.Result{RequeueAfter: time.Minute}, false, nil
			}
			if stderrors.Is(err, errChartTooLarge) {
				// Terminal: the chart is too big for a Fleet Bundle and no amount
				// of retrying changes that. Returning the error instead would spin
				// the workqueue forever, re-downloading the archive from Rancher on
				// every backoff tick, while the workload kept advertising the stale
				// "Component bundles reconciled" message from its last good pass.
				msg := fmt.Sprintf("Component %q cannot be deployed from repo %q: %v", c.ChartName, c.ChartRepo, err)
				setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionFalse, "ChartTooLarge", msg, w.Generation)
				w.Status.Phase = guardPhaseTransition(aiplatformv1alpha1.AIWorkloadPhaseFailed, w.Status.Phase, w.CreationTimestamp.Time)
				return ctrl.Result{}, false, nil
			}
			if stderrors.Is(err, rancher.ErrClusterRepoNotReady) {
				msg := fmt.Sprintf("Waiting for repository %q. If this persists, check its indexing status and credentials.", c.ChartRepo)
				setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionFalse, reasonClusterRepoNotReady, msg, w.Generation)
				w.Status.Phase = guardPhaseTransition(aiplatformv1alpha1.AIWorkloadPhaseFailed, w.Status.Phase, w.CreationTimestamp.Time)
				return ctrl.Result{RequeueAfter: 30 * time.Second}, false, nil
			}
			// Anything else: the cause is unknown and may be transient, so return
			// the error and let the workqueue back off. Set a condition first —
			// without one the object keeps advertising the previous pass's
			// Ready=True while it is stuck.
			msg := fmt.Sprintf("Component %q from repo %q could not be reconciled: %v", c.ChartName, c.ChartRepo, truncateForCondition(err.Error()))
			setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionFalse, "ComponentReconcileFailed", msg, w.Generation)
			w.Status.Phase = guardPhaseTransition(aiplatformv1alpha1.AIWorkloadPhaseFailed, w.Status.Phase, w.CreationTimestamp.Time)
			return ctrl.Result{}, false, err
		}
		for _, k := range desiredHelmOpKeys(w.Name, w.Spec.TargetClusters, []aiplatformv1alpha1.BlueprintComponent{c}, w.Spec.DeployStrategy) {
			expectedDigests[k.Namespace+"/"+k.Name] = digest
			// GitOps HelmOps are created asynchronously by Fleet's GitRepo controller,
			// so record a render baseline once the HelmOp appears (the FleetBundle path
			// records it inside ensureBlueprintHelmOp) so acceptedFalseTerminal can
			// detect a post-baseline Accepted=False rejection without waiting for the
			// operation deadline.
			if w.Spec.DeployStrategy == aiplatformv1alpha1.AIWorkloadDeployGitOps {
				ho, err := r.getHelmOpIn(ctx, k.Namespace, k.Name)
				if err != nil {
					return ctrl.Result{}, false, err
				}
				if ho != nil {
					w.Status.RenderBaselines = upsertRenderBaseline(w.Status.RenderBaselines, aiplatformv1alpha1.RenderBaseline{
						HelmOpUID:           string(ho.GetUID()),
						RenderDigest:        digest,
						RetryEpoch:          r.retryEpochValue(w),
						HelmOpGeneration:    ho.GetGeneration(),
						AcceptedFingerprint: acceptedConditionFingerprint(ho),
					})
				}
			}
		}
	}
	w.Status.ObservedGeneration = w.Generation

	// Step 4: cleanup stale HelmOps, then build component matrix, set phase, and certify.
	// Uses enabledComponents (not bp.Spec.Components): a component the user disabled via
	// ComponentValues.Enabled=false is simply absent from the desired set, so
	// cleanupStaleHelmOps below tears down its HelmOp/Bundle the same way it already
	// handles a component removed by a blueprint version change — no separate deletion
	// path needed.
	keys := desiredHelmOpKeys(w.Name, w.Spec.TargetClusters, enabledComponents, w.Spec.DeployStrategy)
	if err := r.cleanupStaleHelmOps(ctx, w, keys, legacyBundles); err != nil {
		return ctrl.Result{}, false, err
	}
	// Repair Bundles Fleet generated without a chart version (see verifyBundleVersions).
	versionResync, heldCells := r.bundleVersionResync(ctx, w, keys)
	// Prune baselines to match current desired HelmOp UIDs.
	desiredUIDs := r.collectDesiredHelmOpUIDs(ctx, keys)
	w.Status.RenderBaselines = pruneRenderBaselines(w.Status.RenderBaselines, desiredUIDs)
	cells, err := r.buildComponentMatrix(ctx, w, keys, expectedDigests, heldCells)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if !equalComponentStatuses(w.Status.ComponentStatuses, cells) {
		w.Status.ComponentStatuses = cells
	}
	// Derive clusterStatuses from the component matrix (aggregate per clusterId to worst phase).
	clusterStatuses := aggregateClusterStatuses(cells)
	if !equalClusterStatuses(w.Status.ClusterStatuses, clusterStatuses) {
		w.Status.ClusterStatuses = clusterStatuses
	}
	w.Status.Phase = guardPhaseTransition(phaseFromCells(cells), w.Status.Phase, w.CreationTimestamp.Time)
	if len(held) == 0 {
		if err := r.certifyDeployedSource(ctx, w, keys, expectedDigests); err != nil {
			return ctrl.Result{}, false, err
		}
	}
	// Reconcile completed without error: clear any prior Ready=False (e.g. a
	// transient ClusterRepoNotReady) so the condition recovers alongside the
	// phase. Phase reflects rollout state; Ready reflects reconcile success.
	customized, err := isWorkloadCustomized(w, &bp)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	w.Status.Customized = customized

	if msg := dependencyConditionMessage(excludedDependencyEdges(w, enabledComponents), dependsOnNotes); msg != "" {
		setCondition(&w.Status.Conditions, conditionTypeDependencyExcluded, metav1.ConditionTrue, "DependencyExcluded", msg, w.Generation)
	} else {
		setCondition(&w.Status.Conditions, conditionTypeDependencyExcluded, metav1.ConditionFalse, "NoExcludedDependencies",
			"No dependencies were excluded.", w.Generation)
	}

	if len(switching) > 0 {
		// Nothing has failed, so the phase is left alone; look again, less
		// often as the switch ages (Fleet watches still wake it on progress).
		msg := strings.Join(switching, " ")
		if len(held) > 0 {
			msg += " " + heldConditionMessage(held, cells)
		}
		return soonerRequeue(ctrl.Result{RequeueAfter: r.markSwitching(w, msg)}, ctrl.Result{RequeueAfter: versionResync}), true, nil
	}
	if len(held) > 0 {
		setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionFalse, "WaitingForDependencies", truncateForCondition(heldConditionMessage(held, cells)), w.Generation)
		return soonerRequeue(ctrl.Result{RequeueAfter: dependencyHoldRequeue}, ctrl.Result{RequeueAfter: versionResync}), true, nil
	}
	setCondition(&w.Status.Conditions, conditionTypeReady, metav1.ConditionTrue, reasonReconciled, "Component bundles reconciled", w.Generation)
	return ctrl.Result{RequeueAfter: versionResync}, true, nil
}

// validateDependsOn rejects unknown/self/duplicate references and dependency
// cycles. It runs before rendering in reconcileBlueprintStatus. A dependency on
// a component disabled for this workload is NOT an error here — resolveDependsOnNames
// drops that edge from the rendered spec.dependsOn instead (see excludedDependencyEdges
// for the resulting non-blocking condition).
func validateDependsOn(bp *aiplatformv1alpha1.Blueprint) error {
	return blueprintdeps.ValidateComponents(bp.Spec.Components)
}

// renderForceSyncGeneration reports whether a rendered HelmOp (or embedded-chart
// Bundle) should carry spec.forceSyncGeneration for the given retry epoch. Fleet
// declares the field with omitempty and writes the whole HelmOp back when it adds
// its finalizer, so an explicit 0 is dropped there; re-applying it would change
// the spec right after creation, while Fleet is still resolving the chart
// version, and a Fleet reconcile that reads a stale cached status then writes the
// Bundle without a chart version (the agent installs the newest chart instead of
// the pinned one). Omitting the field at 0 is equivalent for Fleet and keeps the
// applied spec stable. The epoch never decreases, so once set the field stays set.
func renderForceSyncGeneration(epoch int64) bool {
	return epoch > 0
}

// retryEpochValue reads the durable retry-epoch counter (default 0). Every desired HelmOp is
// rendered with spec.forceSyncGeneration = this value (omitted while it is 0) so completing a
// retry never resets it.
func (r *AIWorkloadReconciler) retryEpochValue(w *aiplatformv1alpha1.AIWorkload) int64 {
	if w.Annotations == nil {
		return 0
	}
	n, err := strconv.ParseInt(w.Annotations[retryEpochAnnotation], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// isWorkloadCustomized evaluates whether an AIWorkload has configuration drift
// relative to its Blueprint defaults: component exclusions, Helm value overrides,
// install-time deploy-order overrides, or install-time Kustomize overlays. bp may
// already carry dependsOn overrides (blueprintdeps.Apply); Apply never touches
// values, so the values comparison below is still against the Blueprint's own.
func isWorkloadCustomized(w *aiplatformv1alpha1.AIWorkload, bp *aiplatformv1alpha1.Blueprint) (bool, error) {
	if bp == nil {
		return false, nil
	}
	for _, c := range bp.Spec.Components {
		if _, ok := blueprintdeps.OverrideDependsOn(w.Spec.ComponentValues, c.ChartName); ok {
			return true, nil
		}
		if installOverlay(w, c.ChartName) != nil {
			return true, nil
		}
	}
	// Check for component exclusions
	for _, c := range bp.Spec.Components {
		if !isComponentEnabled(w, c.ChartName) {
			return true, nil
		}
	}

	// Check if any component's resolved values differ from the blueprint defaults
	for _, c := range bp.Spec.Components {
		var base map[string]any
		if c.Values != nil && len(c.Values.Raw) > 0 {
			base = make(map[string]any)
			if err := json.Unmarshal(c.Values.Raw, &base); err != nil {
				return false, fmt.Errorf("unmarshal blueprint base values for %s: %w", c.ChartName, err)
			}
		}
		resolved, err := mergedComponentValues(w, c)
		if err != nil {
			return false, fmt.Errorf("resolve component values for %s: %w", c.ChartName, err)
		}
		if (len(base) > 0 || len(resolved) > 0) && !reflect.DeepEqual(base, resolved) {
			return true, nil
		}
	}
	return false, nil
}

// blueprintPolicyViolation enforces the Blueprint policies the API also checks
// up front, since kubectl and GitOps edits bypass the API. It returns the Ready
// reason and message of the first violation, or "" when there is none.
func (r *AIWorkloadReconciler) blueprintPolicyViolation(ctx context.Context, w *aiplatformv1alpha1.AIWorkload, bp *aiplatformv1alpha1.Blueprint) (string, string, error) {
	src := w.Spec.Source.Blueprint
	if blocked, floor, err := r.rollbackBlocked(ctx, w, src.Version); err != nil || blocked {
		if err != nil {
			return "", "", err
		}
		return reasonRollbackDisabled, fmt.Sprintf(
			"Blueprint version %s is older than version %s, which this deployment has deployed or started deploying, and rollback is disabled for this Blueprint; upgrade back to %s by setting spec.source.blueprint.version to %s (or newer).",
			src.Version, floor, floor, floor), nil
	}
	if err := blueprintpolicy.CheckValuesFromNamespaces(bp.Spec.Components, w.Spec.TargetNamespace); err != nil {
		return reasonInvalidValuesFrom, err.Error(), nil
	}
	return "", "", nil
}

// errMinimumSafeVersionPruned marks a render refused because an outdated
// AIWorkload CRD drops status.minimumSafeVersion.
var errMinimumSafeVersionPruned = stderrors.New("the AIWorkload CRD is outdated and drops status.minimumSafeVersion")

const minimumSafeVersionPrunedMessage = "The AIWorkload CRD is outdated and drops status.minimumSafeVersion, which guards this Blueprint's disabled rollback; upgrade the operator chart's CRDs."

// raiseMinimumSafeVersion persists Status.MinimumSafeVersion for the spec
// version of a rollback-disabled Blueprint. Every write that renders the spec
// version (HelmOp, embedded Bundle, GitOps publish, kind switch) calls it
// first, after all pre-render refusals, so a version refused before anything
// renders never raises the floor, and a crash after the write can't lose it.
// It never lowers the floor of the same family. While the field is known to be
// pruned (Ready already CRDOutdated) it probes with a dry run instead of a write.
func (r *AIWorkloadReconciler) raiseMinimumSafeVersion(ctx context.Context, w *aiplatformv1alpha1.AIWorkload) error {
	src := w.Spec.Source.Blueprint
	if src == nil {
		return nil
	}
	floor := blueprintpolicy.FloorFor(w.Status.MinimumSafeVersion, src.Name)
	if floor == src.Version || blueprintpolicy.Highest(floor, src.Version) != src.Version {
		return nil
	}
	var bp aiplatformv1alpha1.Blueprint
	if err := r.Get(ctx, types.NamespacedName{Name: naming.BlueprintCRName(src.Name, src.Version)}, &bp); err != nil {
		return client.IgnoreNotFound(err)
	}
	if bp.Spec.Rollback != aiplatformv1alpha1.RollbackDisabled {
		return nil
	}
	want := blueprintpolicy.MinimumSafeVersion(src.Name, src.Version)
	if readyReason(w) == reasonCRDOutdated {
		probe := w.DeepCopy()
		probe.Status.MinimumSafeVersion = want
		if err := r.Status().Update(ctx, probe, client.DryRunAll); err != nil {
			return err
		}
		if probe.Status.MinimumSafeVersion != want {
			return errMinimumSafeVersionPruned
		}
	}
	prev := w.Status.MinimumSafeVersion
	w.Status.MinimumSafeVersion = want
	if err := r.Status().Update(ctx, w); err != nil {
		w.Status.MinimumSafeVersion = prev
		return err
	}
	if w.Status.MinimumSafeVersion != want {
		return errMinimumSafeVersionPruned
	}
	return nil
}

// filterEnabledComponents returns the subset of a Blueprint's components that are enabled for
// this AIWorkload. A component is disabled only when an override matches it by ChartName AND
// explicitly sets Enabled=false; no matching override (or Enabled left nil) keeps the component
// enabled, so every AIWorkload predating this field deploys every component exactly as before.
func filterEnabledComponents(w *aiplatformv1alpha1.AIWorkload, components []aiplatformv1alpha1.BlueprintComponent) []aiplatformv1alpha1.BlueprintComponent {
	enabled := make([]aiplatformv1alpha1.BlueprintComponent, 0, len(components))
	for _, c := range components {
		if isComponentEnabled(w, c.ChartName) {
			enabled = append(enabled, c)
		}
	}
	return enabled
}

// isComponentEnabled reports whether a Blueprint component (by ChartName) should be deployed,
// per resolveComponentValues' override-matching convention (first match wins).
func isComponentEnabled(w *aiplatformv1alpha1.AIWorkload, chartName string) bool {
	for _, ov := range w.Spec.ComponentValues {
		if ov.ComponentName != chartName {
			continue
		}
		return ov.Enabled == nil || *ov.Enabled
	}
	return true
}

// installOverlay returns the install-time Kustomize overlay for a Blueprint
// component, per the same first-matching-override convention as isComponentEnabled.
func installOverlay(w *aiplatformv1alpha1.AIWorkload, chartName string) *aiplatformv1alpha1.ComponentKustomize {
	for _, ov := range w.Spec.ComponentValues {
		if ov.ComponentName == chartName {
			return ov.Kustomize
		}
	}
	return nil
}

// resolveComponentValues returns the values a component renders with: the
// Blueprint values with the install override merged on (mergedComponentValues),
// then every automatic-value sentinel replaced by its pin in status.
func resolveComponentValues(w *aiplatformv1alpha1.AIWorkload, c aiplatformv1alpha1.BlueprintComponent) (map[string]any, error) {
	vals, err := mergedComponentValues(w, c)
	if err != nil {
		return nil, err
	}
	if err := applyResolvedValues(vals, c.ChartName, w.Status.ResolvedValues); err != nil {
		return nil, err
	}
	return vals, nil
}

// ociChartRef builds the OCI chart reference a Fleet HelmOp pulls from. Fleet
// treats helm.repo as the full OCI chart path and appends the version tag, so
// the operator hands it "<registry>/<namespace>/<chart>". A namespace-style OCI
// repo needs the chart name appended, e.g. oci://registry.example.com/charts
// with chart "app" -> oci://registry.example.com/charts/app.
//
// Some publishers instead give each chart its own OCI repository, so the
// ClusterRepo URL already terminates at the chart (e.g.
// oci://registry.example.com/project/app with chart "app"). Blindly appending
// the chart name there doubles the trailing segment (.../app/app) and the pull
// is denied. Skip the append when the URL already ends in the chart segment so
// both layouts resolve.
func ociChartRef(repoURL, chartName string) string {
	trimmed := strings.TrimSuffix(repoURL, "/")
	if chartName == "" || strings.HasSuffix(trimmed, "/"+chartName) {
		return trimmed
	}
	return trimmed + "/" + chartName
}

// resolveDependsOn renders a component's Fleet spec.dependsOn (also hashed into its
// digest/fingerprint); nil for no deps or fleetDependsOnNone.
func resolveDependsOn(w *aiplatformv1alpha1.AIWorkload, deps []string, mode fleetDependsOnMode) []any {
	names := resolveDependsOnNames(w, deps)
	if names == nil || mode == fleetDependsOnNone {
		return nil
	}
	out := make([]any, 0, len(names))
	for _, n := range names {
		out = append(out, map[string]any{
			"name":           n,
			"acceptedStates": append([]any(nil), fleetDependsOnAcceptedStates...),
		})
	}
	return out
}

// resolveDependsOnNames returns the sorted bundle names for a component's ENABLED
// dependencies. Dependencies excluded for this workload (ComponentValues.Enabled=false)
// are dropped: their bundles are never rendered, so a spec.dependsOn on them would make
// Fleet wait forever. Dropped edges are surfaced via the DependencyExcluded condition.
func resolveDependsOnNames(w *aiplatformv1alpha1.AIWorkload, deps []string) []string {
	if len(deps) == 0 {
		return nil
	}
	names := make([]string, 0, len(deps))
	for _, d := range deps {
		if !isComponentEnabled(w, d) {
			continue
		}
		names = append(names, blueprintBundleName(w.Name, d))
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	return names
}

// dependencyConditionMessage builds the DependencyExcluded condition message from
// edges dropped because their dependency is excluded and from notes describing
// install-time order overrides that were adjusted (stale names dropped, cycles
// reverted to blueprint order). Empty when nothing was dropped or adjusted.
func dependencyConditionMessage(excludedEdges, overrideNotes []string) string {
	var parts []string
	if len(excludedEdges) > 0 {
		parts = append(parts, "Deployed without excluded dependencies: "+strings.Join(excludedEdges, ", "))
	}
	if len(overrideNotes) > 0 {
		parts = append(parts, "Deployed with dependency fallbacks: "+strings.Join(overrideNotes, ", "))
	}
	return strings.Join(parts, "; ")
}

// excludedDependencyEdges returns "<component> -> <excludedDep>" for each enabled
// component whose dependency was dropped because it is excluded from this workload.
func excludedDependencyEdges(w *aiplatformv1alpha1.AIWorkload, components []aiplatformv1alpha1.BlueprintComponent) []string {
	var edges []string
	for _, c := range components { // pass enabledComponents
		for _, d := range c.DependsOn {
			if !isComponentEnabled(w, d) {
				edges = append(edges, c.ChartName+" -> "+d)
			}
		}
	}
	sort.Strings(edges)
	return edges
}

// setHelmChartSource points a HelmOp helm spec at its chart. An HTTP repo takes
// the repo URL plus a chart name; an OCI repo takes the full chart reference
// in repo alone (see ociChartRef).
func setHelmChartSource(helmSpec map[string]any, repoURL, chartName string, isOCI bool) {
	if isOCI {
		helmSpec["repo"] = ociChartRef(repoURL, chartName)
		return
	}
	helmSpec["repo"] = repoURL
	helmSpec["chart"] = chartName
}

// resolveKustomizeOverlay returns the overlay files for a component's Kustomize
// config, plus the resolved commit for a git-ref source ("" for inline Files —
// there's nothing to move underneath an embedded overlay). Inline Files are
// returned verbatim; a GitRef is resolved against its git-backed ClusterRepo,
// cloned, and read at pin (the commit the fingerprint recorded) or, when pin
// is empty, at the repo's indexed commit.
func (r *AIWorkloadReconciler) resolveKustomizeOverlay(ctx context.Context, c aiplatformv1alpha1.BlueprintComponent, pin string) (files map[string]string, commit string, err error) {
	k := c.Kustomize
	if k == nil {
		return nil, "", nil
	}
	if err := kustomizeoverlay.Validate(k); err != nil {
		return nil, "", fmt.Errorf("kustomize overlay for %s: %w", c.ChartName, err)
	}
	if len(k.Files) > 0 {
		return k.Files, "", nil
	}
	info, err := r.overlayRepo(ctx, k.GitRef.ChartRepo)
	if err != nil {
		return nil, "", err
	}
	indexed := pin
	if indexed == "" {
		if indexed, err = indexedCommit(k.GitRef.ChartRepo, info); err != nil {
			return nil, "", err
		}
	}
	var auth *gogithttp.BasicAuth
	// The clientSecret's cacerts is trusted as well as spec.caBundle, as for chart pulls.
	ca := info.CABundle
	if info.ClientSecret != "" {
		sec := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: info.ClientSecretNS, Name: info.ClientSecret}, sec); err != nil {
			return nil, "", fmt.Errorf("read clientSecret %q for overlay repo %q: %w", info.ClientSecret, k.GitRef.ChartRepo, err)
		}
		if p := string(sec.Data["password"]); p != "" {
			auth = &gogithttp.BasicAuth{Username: string(sec.Data["username"]), Password: p}
		}
		if extra := sec.Data["cacerts"]; len(extra) > 0 {
			ca = append(append(append([]byte{}, ca...), '\n'), extra...)
		}
	}
	gc := igit.NewForRepo(info.GitRepo, info.GitBranch, auth, ca, info.InsecureSkipTLSVerify)
	raw, err := gc.ReadDir(ctx, k.GitRef.Path, indexed)
	if err != nil {
		return nil, "", fmt.Errorf("read overlay %q from %q: %w", k.GitRef.Path, k.GitRef.ChartRepo, err)
	}
	// ReadDir returns keys relative to k.GitRef.Path (the prefix stripped), but
	// spec.kustomize.dir is rendered as c.Kustomize.Dir — Fleet looks for the
	// overlay under "<Dir>/...". Re-key so the embedded files live under Dir,
	// matching inline overlays (Task 7 already writes "<dir>/kustomization.yaml").
	files = rekeyUnderDir(raw, k.Dir)
	if err := kustomizeoverlay.ValidateFiles(k.Dir, files); err != nil {
		return nil, "", fmt.Errorf("kustomize overlay for %s in repo %q: %w", c.ChartName, k.GitRef.ChartRepo, err)
	}
	return files, indexed, nil
}

// overlayRepo resolves the ClusterRepo a gitRef overlay is read from. Only
// custom git repos registered in AI Factory settings are allowed: the overlay
// is cloned in memory, and Rancher's own chart repos are far too large for that.
func (r *AIWorkloadReconciler) overlayRepo(ctx context.Context, name string) (clusterRepoInfo, error) {
	info, err := r.resolveClusterRepo(ctx, name)
	if err != nil {
		return clusterRepoInfo{}, fmt.Errorf("resolve overlay repo %q: %w", name, err)
	}
	if info.Kind != repoKindGit {
		return clusterRepoInfo{}, fmt.Errorf("kustomize gitRef repo %q is not git-backed", name)
	}
	if !info.Custom {
		return clusterRepoInfo{}, fmt.Errorf("kustomize gitRef repo %q is not a custom repository from AI Factory settings", name)
	}
	// The Fleet agent applies the overlay with its own privileges, so plain HTTP
	// is refused; SSH is not supported. TLS verification follows the ClusterRepo
	// (an admin may opt out with insecureSkipTLSVerify).
	if !isHTTPSGitURL(info.GitRepo) {
		return clusterRepoInfo{}, fmt.Errorf("kustomize gitRef repo %q uses %q; overlays need an https:// git URL (plain http:// and SSH are not supported)", name, info.GitRepo)
	}
	return info, nil
}

func isHTTPSGitURL(u string) bool {
	return strings.HasPrefix(strings.ToLower(u), "https://")
}

// rekeyUnderDir prefixes every file key with dir + "/", so a files map whose
// keys are relative to some external root (e.g. git.ReadDir's output, which
// strips the cloned path prefix) lines up with spec.kustomize.dir, which Fleet
// resolves against the bundle root.
func rekeyUnderDir(in map[string]string, dir string) map[string]string {
	if dir == "" {
		return in
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[dir+"/"+k] = v
	}
	return out
}

// ensureBlueprintHelmOp creates (or patches) the HelmOp for one blueprint component.
func (r *AIWorkloadReconciler) ensureBlueprintHelmOp(
	ctx context.Context,
	w *aiplatformv1alpha1.AIWorkload,
	c aiplatformv1alpha1.BlueprintComponent,
	bundleName string,
) (string, error) {
	repoInfo, err := r.resolveClusterRepo(ctx, c.ChartRepo)
	if err != nil {
		return "", fmt.Errorf("resolve repo %q: %w", c.ChartRepo, err)
	}

	// Git-backed ClusterRepos have no HTTP/OCI URL a HelmOp could pull from; the
	// operator fetches the chart from Rancher and deploys it as an embedded Fleet
	// Bundle instead.
	want := kindHelmOp
	if usesEmbeddedChart(w, c, repoInfo) {
		want = kindEmbeddedBundle
	}
	if err := r.ensureComponentKind(ctx, w, c, bundleName, want, false, r.embeddedValidator(ctx, w, c, bundleName, repoInfo, want)); err != nil {
		return "", err
	}
	if want == kindEmbeddedBundle {
		return r.ensureEmbeddedChartBundle(ctx, w, c, bundleName, repoInfo, false)
	}

	isOCI := strings.HasPrefix(repoInfo.URL, "oci://")
	helmSpec := map[string]any{
		"version": c.ChartVersion,
		// releaseName uses the chart name (not the full bundleName) so chart
		// sub-resources templated as `{{ .Release.Name }}-foo` fit under the
		// 63-char DNS-label limit. bundleName already includes the workload
		// name and component slug for uniqueness in fleet-default, so on long
		// blueprints the bundleName-derived release name burned all the chart's
		// remaining headroom — e.g. nvidia-blueprint-rag's `-etcd-headless`
		// (14 chars) tipped a 52-char release past 63 and Kubernetes rejected
		// the Service. Helm release names are unique per (cluster, namespace),
		// and Blueprint components are addressed by chart name, so the chart
		// name alone is the right level of granularity here. A component may
		// override this default via its ReleaseName (componentReleaseName).
		"releaseName": capReleaseName(componentReleaseName(c)),
		// Disable Fleet's ${ } value templating: we resolve all values ourselves,
		// and upstream charts legitimately use ${ } (e.g. OTel ${env:MY_POD_IP}),
		// which Fleet would otherwise mis-parse as a template function.
		"disablePreProcess": true,
		// takeOwnership lets the chart's Helm install adopt resources we
		// pre-delivered (ngc-secret, ngc-api, suse-ai-pull-combined via the
		// pull-secret bundle). Many NVIDIA NIM-family charts template their
		// own ngc-secret resource by default — without takeOwnership, the
		// install aborts with "Secret ... cannot be imported into the
		// current release: invalid ownership metadata; key meta.helm.sh/
		// release-name must equal ...". The pull-secret bundle's Helm
		// wrapper stamps a different release-name on those secrets, so the
		// workload chart can't claim them. takeOwnership says "claim them
		// anyway", which is the right call here: the secrets logically
		// belong to whichever workload uses them.
		"takeOwnership": true,
	}
	setHelmChartSource(helmSpec, repoInfo.URL, c.ChartName, isOCI)
	vals, err := resolveComponentValues(w, c)
	if err != nil {
		return "", fmt.Errorf("resolve component values for %s: %w", c.ChartName, err)
	}
	// Per-component namespace (ai-factory's componentNamespace helper) lets a
	// blueprint component override the workload-level TargetNamespace. The
	// injector and the HelmOp's defaultNamespace below both consume this.
	ns := componentNamespace(w, c)
	if err := r.injectComponentPullSecrets(ctx, w, c, repoInfo, ns, vals); err != nil {
		return "", fmt.Errorf("inject secrets for %s: %w", c.ChartName, err)
	}
	adaptPullSecretShapeForChart(c.ChartName, vals)
	if len(vals) > 0 {
		helmSpec["values"] = vals
	}
	valuesFrom := valuesFromSpec(c)
	if valuesFrom != nil {
		helmSpec["valuesFrom"] = valuesFrom
	}

	epoch := r.retryEpochValue(w)
	dependsOn := resolveDependsOn(w, c.DependsOn, r.fleetDependsOnMode(ctx))

	digest := perHelmOpRenderDigest(ComponentRenderInputs{
		ChartRepo:    c.ChartRepo,
		ChartName:    c.ChartName,
		ChartVersion: c.ChartVersion,
		ReleaseName:  digestReleaseName(c),
		Namespace:    ns,
		Vendor:       string(c.Vendor),
		ExtraVendors: extraVendorStrings(c.AdditionalPullSecretVendors),
		RepoURL:      repoInfo.URL,
		Targets:      w.Spec.TargetClusters,
		Values:       vals,
		DependsOn:    dependsOn,
		ValuesFrom:   valuesFrom,
	})

	localTargets, downstreamTargets := splitWorkloadTargets(w)
	if err := r.raiseMinimumSafeVersion(ctx, w); err != nil {
		return "", err
	}

	for _, pair := range []struct {
		ns      string
		targets []any
	}{
		{"fleet-local", localTargets},
		{"fleet-default", downstreamTargets},
	} {
		if len(pair.targets) == 0 {
			continue
		}

		if repoInfo.ClientSecret != "" {
			if err := r.ensureFleetAuthSecret(ctx, pair.ns, repoInfo.ClientSecretNS, repoInfo.ClientSecret); err != nil {
				log.FromContext(ctx).Error(err, "could not sync auth secret to fleet namespace",
					"namespace", pair.ns, "secret", repoInfo.ClientSecret)
			}
		}

		ho := &unstructured.Unstructured{}
		ho.SetGroupVersionKind(helmOpGVK)
		ho.SetName(bundleName)
		ho.SetNamespace(pair.ns)
		ho.SetLabels(map[string]string{workloadUIDLabel: string(w.UID)})
		_ = unstructured.SetNestedStringMap(ho.Object, map[string]string{
			renderDigestLabel: renderDigestLabelValue(digest),
			workloadUIDLabel:  string(w.UID),
		}, "spec", "labels")
		// defaultNamespace (not namespace): targets the release namespace without
		// forcing every resource into it. Fleet's strict `namespace` field rejects
		// any cluster-scoped resource (ClusterRole, CRD, webhook), which breaks
		// operator/CRD-bearing charts.
		_ = unstructured.SetNestedField(ho.Object, ns, "spec", "defaultNamespace")
		_ = unstructured.SetNestedField(ho.Object, helmSpec, "spec", "helm")
		// forceSyncGeneration lives at the HelmOp spec top level (HelmOpSpec embeds
		// BundleSpec→BundleDeploymentOptions inline), NOT under spec.helm — Fleet's HelmOp
		// schema declares spec.forceSyncGeneration and rejects spec.helm.forceSyncGeneration.
		// Omitted at epoch 0 (see renderForceSyncGeneration).
		if renderForceSyncGeneration(epoch) {
			_ = unstructured.SetNestedField(ho.Object, epoch, "spec", "forceSyncGeneration")
		}
		_ = unstructured.SetNestedSlice(ho.Object, pair.targets, "spec", "targets")
		if dependsOn != nil {
			_ = unstructured.SetNestedSlice(ho.Object, dependsOn, "spec", "dependsOn")
		}
		if repoInfo.ClientSecret != "" {
			_ = unstructured.SetNestedField(ho.Object, repoInfo.ClientSecret, "spec", "helmSecretName")
		}

		// Pause the HelmOp in Fleet while its cluster may run a newer chart than
		// the pin and deploying the pin would downgrade that chart (see holdHelmOp).
		held, err := r.holdHelmOp(ctx, w, pair.ns, bundleName)
		if err != nil {
			return "", fmt.Errorf("check HelmOp %s/%s for an unpinned chart: %w", pair.ns, bundleName, err)
		}
		if held {
			log.FromContext(ctx).Info("Pausing HelmOp: an unpinned chart was installed and deploying the pin would downgrade the chart",
				"namespace", pair.ns, "name", bundleName)
			_ = unstructured.SetNestedField(ho.Object, true, "spec", "paused")
		}

		if err := r.Patch(ctx, ho, client.Apply,
			client.ForceOwnership,
			client.FieldOwner("aif-operator"),
		); err != nil {
			return "", fmt.Errorf("patch HelmOp %s/%s: %w", pair.ns, bundleName, err)
		}

		// Record baseline after successful Patch: the HelmOp now carries UID, generation,
		// and the current render digest label. Upsert a baseline entry for this HelmOp.
		w.Status.RenderBaselines = upsertRenderBaseline(w.Status.RenderBaselines, aiplatformv1alpha1.RenderBaseline{
			HelmOpUID:           string(ho.GetUID()),
			RenderDigest:        digest,
			RetryEpoch:          epoch,
			HelmOpGeneration:    ho.GetGeneration(),
			AcceptedFingerprint: acceptedConditionFingerprint(ho),
		})
	}
	return digest, nil
}

const (
	defaultAppCollectionHost = "dp.apps.rancher.io"
	defaultSUSERegistryHost  = "registry.suse.com"
	defaultNvidiaHost        = "nvcr.io"
	combinedPullSecretName   = "suse-ai-pull-combined"

	nvidiaImagePullSecretName = "ngc-secret"
	nvidiaAPISecretName       = "ngc-api"
)

// nvidiaAPISecretKeys are the env-var names different NVIDIA chart families
// expect for the same NGC API token. We populate all of them so charts that
// read any one of them work without per-chart tuning:
//   - NGC_API_KEY: original SUSE-AI / NIM convention
//   - NGC_CLI_API_KEY: ngc-cli auth (used by some NIM containers)
//   - NVIDIA_API_KEY: nvidia-blueprints (e.g. nvidia-blueprint-rag)
var nvidiaAPISecretKeys = []string{"NGC_API_KEY", "NGC_CLI_API_KEY", "NVIDIA_API_KEY"}

// ngcAPISecretData builds the ngc-api Opaque secret payload with all
// nvidiaAPISecretKeys mapped to the same token value.
func ngcAPISecretData(token string) map[string][]byte {
	out := make(map[string][]byte, len(nvidiaAPISecretKeys))
	for _, k := range nvidiaAPISecretKeys {
		out[k] = []byte(token)
	}
	return out
}

// secretInjector configures Helm values for a blueprint component so its
// rendered workloads can pull images and access vendor APIs. Each implementation
// owns the namespace-scoped Secret objects it requires and the Helm-values paths
// it writes. A no-op Apply (e.g., missing credentials) is acceptable; Helm will
// surface the resulting ImagePullBackOff downstream.
type secretInjector interface {
	// Apply sets value-path references in vals and returns the names of the
	// Secrets the operator will deliver (used by reconcilePullSecrets/
	// deliverPullSecrets to attach them to ServiceAccounts and ship them to
	// every target cluster).
	//
	// writeLocal gates the local-cluster side effects only: when true, the
	// Secret (and its namespace) are persisted on the operator's own cluster
	// through cc. When false — a downstream-only workload — nothing is written
	// locally; deliverPullSecrets ships the Secret + namespace to the target
	// cluster via a Fleet Bundle instead. The returned names and the vals
	// mutation happen regardless of writeLocal (bug 862).
	Apply(ctx context.Context, cc cluster.Client, targetNamespace string, repoInfo clusterRepoInfo, vals map[string]any, writeLocal bool) (createdSecretNames []string, err error)
}

// suseInjector preserves the historical combined-secret behavior: one
// dockerconfigjson covering every configured registry, written into both
// imagePullSecrets and global.imagePullSecrets.
type suseInjector struct{ r *AIWorkloadReconciler }

func (s *suseInjector) Apply(ctx context.Context, cc cluster.Client, targetNamespace string, repoInfo clusterRepoInfo, vals map[string]any, writeLocal bool) ([]string, error) {
	name, err := s.r.ensureCombinedPullSecret(ctx, cc, targetNamespace, repoInfo, writeLocal)
	if err != nil {
		log.FromContext(ctx).Error(err, "could not create image pull secret", "namespace", targetNamespace)
		return nil, nil
	}
	if name == "" {
		return nil, nil
	}
	pullSecrets := []any{map[string]any{"name": name}}
	setPullSecretsUnlessChosen(vals, pullSecrets)
	// Merge into the existing global map rather than replacing it — the blueprint
	// may set sibling keys under global (e.g. open-webui's global.tls for the
	// suse-private-ai cert config). Replacing global wholesale dropped those,
	// which made open-webui render an Ingress with an empty TLS host.
	global, _ := vals["global"].(map[string]any)
	if global == nil {
		global = map[string]any{}
	}
	setPullSecretsUnlessChosen(global, pullSecrets)
	vals["global"] = global
	return []string{name}, nil
}

// suseInjectedPullSecretPaths are the value paths suseInjector fills.
var suseInjectedPullSecretPaths = []string{"imagePullSecrets", "global.imagePullSecrets"}

// userClearedPullSecrets returns the suseInjectedPullSecretPaths that the
// workload's own override for c sets to an empty list or null, with that value.
// The user chose no pull secret there, so the combined secret is not filled in
// (an empty list declared by the Blueprint is a placeholder and still is).
func userClearedPullSecrets(w *aiplatformv1alpha1.AIWorkload, c aiplatformv1alpha1.BlueprintComponent) (map[string]any, error) {
	override, err := autovalues.Override(c, w.Spec.ComponentValues)
	if err != nil || override == nil {
		return nil, err
	}
	cleared := map[string]any{}
	for _, path := range suseInjectedPullSecretPaths {
		v, ok := autovalues.Get(override, path)
		if !ok {
			continue
		}
		if list, isList := v.([]any); v == nil || (isList && len(list) == 0) {
			cleared[path] = v
		}
	}
	return cleared, nil
}

// setPullSecretsUnlessChosen writes the combined secret at m["imagePullSecrets"]
// unless a non-empty list is already there: a secret the Blueprint or the user
// chose, such as a private registry's, must not be replaced by the combined one,
// which carries every configured registry credential. An empty list is the
// placeholder Blueprints declare for the injector to fill.
func setPullSecretsUnlessChosen(m map[string]any, pullSecrets []any) {
	if chosen, ok := m["imagePullSecrets"].([]any); ok && len(chosen) > 0 {
		return
	}
	m["imagePullSecrets"] = pullSecrets
}

// nvidiaInjector creates the conventional ngc-secret + ngc-api in the target
// namespace and writes both common pull-secret value paths. NVIDIA charts honor
// either the standard k8s pod-spec list-of-objects shape (imagePullSecrets) or
// the k8s-nim-operator flat-string shape (image.pullSecrets); writing both
// covers the surveyed NIM chart families.
//
// chartName is the component's chart. It gates the one value shape that is
// specific to a single chart (see injectNvidiaPullSecretRefs).
type nvidiaInjector struct {
	r         *AIWorkloadReconciler
	chartName string
}

func (n *nvidiaInjector) Apply(ctx context.Context, cc cluster.Client, targetNamespace string, repoInfo clusterRepoInfo, vals map[string]any, writeLocal bool) ([]string, error) {
	l := log.FromContext(ctx)

	dockerCfg, err := n.r.buildNGCDockerConfig(ctx)
	if err != nil {
		return nil, err
	}
	if dockerCfg == nil {
		l.Info("nvidia injector: credentials not configured, skipping", "namespace", targetNamespace)
		return nil, nil
	}

	var s aiplatformv1alpha1.Settings
	if err := n.r.Get(ctx, types.NamespacedName{Namespace: n.r.OperatorNamespace, Name: operatorSettingsName}, &s); err != nil {
		return nil, nil
	}
	_, token, ok, err := n.r.readRegistryCredentials(ctx, credentials.RegistryNvidia, s.Spec.Nvidia.UserSecretRef, s.Spec.Nvidia.TokenSecretRef)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}

	// Persist the ngc-secret / ngc-api Secrets onto the operator's own cluster
	// only when the workload targets it. For a downstream-only workload
	// deliverPullSecrets rebuilds and ships them (and their namespace) to the
	// target cluster via a Fleet Bundle; writing them locally would leave an
	// orphan namespace on the management cluster (bug 862). The returned names
	// and the vals mutation below happen regardless so the chart references the
	// secrets and the delivery is recorded.
	if writeLocal {
		if err := n.r.ensureNamespace(ctx, targetNamespace); err != nil {
			return nil, err
		}
		pullSecret := &corev1.Secret{}
		pullSecret.Name = nvidiaImagePullSecretName
		pullSecret.Namespace = targetNamespace
		pullSecret.Type = corev1.SecretTypeDockerConfigJson
		pullSecret.Data = map[string][]byte{corev1.DockerConfigJsonKey: dockerCfg}
		if err := cc.ApplySecret(ctx, pullSecret); err != nil {
			return nil, fmt.Errorf("apply %s/%s: %w", targetNamespace, nvidiaImagePullSecretName, err)
		}

		apiSecret := &corev1.Secret{}
		apiSecret.Name = nvidiaAPISecretName
		apiSecret.Namespace = targetNamespace
		apiSecret.Type = corev1.SecretTypeOpaque
		apiSecret.Data = ngcAPISecretData(token)
		if err := cc.ApplySecret(ctx, apiSecret); err != nil {
			return nil, fmt.Errorf("apply %s/%s: %w", targetNamespace, nvidiaAPISecretName, err)
		}
	}

	injectNvidiaPullSecretRefs(vals, n.chartName)
	// NVIDIA blueprint charts (aiq-aira, nvidia-blueprint-rag, ...) commonly
	// template their own ngc-secret / ngc-api from `imagePullSecret.password` /
	// `ngcApiSecret.password`. Those values default to "" — and with the
	// workload HelmOp's takeOwnership:true the chart adopts the operator's
	// pre-delivered secret and then OVERWRITES its data with the empty
	// template, breaking image pulls. Disable the chart's secret templating
	// so our pre-delivered Secret survives.
	disableChartSecretCreation(vals, "imagePullSecret", nvidiaImagePullSecretName)
	disableChartSecretCreation(vals, "ngcApiSecret", nvidiaAPISecretName)
	return []string{nvidiaImagePullSecretName, nvidiaAPISecretName}, nil
}

// buildNGCDockerConfig reads NVIDIA Settings + credentials from the operator
// namespace and returns the marshaled dockerconfigjson bytes. Returns
// (nil, nil) when credentials are not configured or unreadable — callers
// should treat this as "no NGC secret to deliver this round" and skip.
// Returns (nil, err) only on a hard error like JSON marshaling failure.
func (r *AIWorkloadReconciler) buildNGCDockerConfig(ctx context.Context) ([]byte, error) {
	var s aiplatformv1alpha1.Settings
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.OperatorNamespace, Name: operatorSettingsName}, &s); err != nil {
		return nil, nil
	}
	user, token, ok, err := r.readRegistryCredentials(ctx, credentials.RegistryNvidia, s.Spec.Nvidia.UserSecretRef, s.Spec.Nvidia.TokenSecretRef)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	host := defaultNvidiaHost
	if s.Spec.RegistryEndpoints != nil && s.Spec.RegistryEndpoints.Nvidia != "" {
		host = s.Spec.RegistryEndpoints.Nvidia
	}
	cfg, err := json.Marshal(map[string]any{
		"auths": map[string]any{host: dockerAuthEntry(user, token)},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal ngc dockerconfigjson: %w", err)
	}
	return cfg, nil
}

// localCC returns a cluster.Client bound to the operator's own cluster.
// Use this at call sites that write Secrets that should live on the
// operator's cluster (i.e., the local-only path). Task 2.x will introduce
// per-target-cluster client selection for the cross-cluster delivery path.
func (r *AIWorkloadReconciler) localCC() cluster.Client {
	return cluster.NewLocalClient(r.Client, r.Scheme)
}

// injectorFor returns the secretInjector for a component vendor. Unknown or
// empty vendors fall back to the SUSE profile defensively; the CRD default
// fills the field in practice. chartName is the component's chart; the NVIDIA
// injector uses it to gate chart-specific value shapes.
func (r *AIWorkloadReconciler) injectorFor(vendor aiplatformv1alpha1.ComponentVendor, chartName string) secretInjector {
	switch vendor {
	case aiplatformv1alpha1.ComponentVendorNvidia:
		return &nvidiaInjector{r: r, chartName: chartName}
	default:
		return &suseInjector{r: r}
	}
}

// injectorForRepo picks the pull-secret injector for a chart, gating on the
// resolved repo first. Custom (admin-defined) repos get the customRepoInjector,
// which delivers only the repo's own credentials: the UI classifies every
// non-NVIDIA app as vendor "suse", so without this gate a custom-repo app would
// fall through to the suseInjector and be pulled with SUSE registry
// credentials. Non-custom repos keep the vendor-based selection.
func (r *AIWorkloadReconciler) injectorForRepo(vendor aiplatformv1alpha1.ComponentVendor, repoInfo clusterRepoInfo, chartName string) secretInjector {
	if repoInfo.Custom {
		return &customRepoInjector{r: r}
	}
	return r.injectorFor(vendor, chartName)
}

// injectComponentPullSecrets runs the component's primary injector against vals
// and each additional pull-secret vendor's injector against a throwaway map, so
// the extras deliver Secrets without touching the chart's values. It records the
// secret names on w.Status.PullSecretDeliveries for ns (the merge deduplicates). On a custom
// repo every vendor resolves to the repo's own injector, so no vendor's
// credentials leak into it. A built-in chart has no images, so it gets no primary
// injector; only its additional vendors are delivered, for its overlay.
func (r *AIWorkloadReconciler) injectComponentPullSecrets(ctx context.Context, w *aiplatformv1alpha1.AIWorkload, c aiplatformv1alpha1.BlueprintComponent, repoInfo clusterRepoInfo, ns string, vals map[string]any) error {
	writeLocal := targetsLocalCluster(w)
	var names []string
	if repoInfo.Kind != repoKindBuiltin {
		injector := r.injectorForRepo(c.Vendor, repoInfo, c.ChartName)
		var cleared map[string]any
		if _, ok := injector.(*suseInjector); ok {
			var err error
			if cleared, err = userClearedPullSecrets(w, c); err != nil {
				return err
			}
		}
		var err error
		if names, err = injector.Apply(ctx, r.localCC(), ns, repoInfo, vals, writeLocal); err != nil {
			return err
		}
		for path, v := range cleared {
			autovalues.Set(vals, path, v)
		}
	}
	for _, v := range c.AdditionalPullSecretVendors {
		extra, err := r.injectorForRepo(v, repoInfo, c.ChartName).Apply(ctx, r.localCC(), ns, repoInfo, map[string]any{}, writeLocal)
		if err != nil {
			return err
		}
		names = append(names, extra...)
	}
	w.Status.PullSecretDeliveries = mergePullSecretDelivery(w.Status.PullSecretDeliveries, ns, names)
	return nil
}

// readBasicAuthSecret reads the username/password keys from a basic-auth Secret
// (the shape Rancher ClusterRepo clientSecrets use). Returns ("", "", err) only
// when the Secret itself cannot be read; a missing key just comes back empty.
func (r *AIWorkloadReconciler) readBasicAuthSecret(ctx context.Context, ns, name string) (user, pass string, err error) {
	user, pass, _, err = r.readRepoAuthSecret(ctx, ns, name)
	return user, pass, err
}

// readRepoAuthSecret is readBasicAuthSecret plus the cacerts key, where the
// managed registry repos keep their CA.
func (r *AIWorkloadReconciler) readRepoAuthSecret(ctx context.Context, ns, name string) (user, pass string, caCerts []byte, err error) {
	src := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, src); err != nil {
		return "", "", nil, err
	}
	return string(src.Data["username"]), string(src.Data["password"]), src.Data["cacerts"], nil
}

// ensureCombinedPullSecret creates (or updates) a single kubernetes.io/dockerconfigjson secret
// in targetNamespace whose "auths" map covers ALL configured registries: the component's own
// chartRepo, ApplicationCollection, and SUSERegistry from Settings. This ensures subchart
// images pulled from a different registry than the parent chart are also authenticated.
// Returns the secret name, or "" if no credentials are available.
func (r *AIWorkloadReconciler) ensureCombinedPullSecret(ctx context.Context, cc cluster.Client, targetNamespace string, repoInfo clusterRepoInfo, writeLocal bool) (string, error) {
	auths := map[string]any{}

	// Component's own chartRepo credentials. The Settings-derived registries
	// are appended below; for the local path this gives the most complete
	// coverage (chart-pull host + every image host the chart may reference).
	// Git repos are skipped: their clientSecret is git-clone auth, not an
	// image-registry credential, and their URL is empty — Host("") would key it
	// under a bogus "" host in the dockerconfigjson.
	if repoInfo.ClientSecret != "" && repoInfo.Kind != repoKindGit {
		if host := registryurl.Host(repoInfo.URL); host != "" {
			if u, p, err := r.readBasicAuthSecret(ctx, repoInfo.ClientSecretNS, repoInfo.ClientSecret); err == nil && u != "" && p != "" {
				auths[host] = dockerAuthEntry(u, p)
			}
		}
	}

	r.addSUSESettingsAuths(ctx, auths)

	if len(auths) == 0 {
		return "", nil
	}

	// Persist the secret onto the operator's own cluster only when the workload
	// targets it. For a downstream-only workload deliverPullSecrets rebuilds and
	// ships the secret (and its namespace) to the target cluster via a Fleet
	// Bundle; writing it locally would leave an orphan namespace on the
	// management cluster (bug 862). The name is still returned so the caller can
	// wire imagePullSecrets into the chart values and record the delivery.
	if !writeLocal {
		return combinedPullSecretName, nil
	}

	dockerCfg, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		return "", err
	}

	// The target namespace may not exist yet — a component pinned to a fixed
	// namespace is often new, and Fleet only creates it later when the HelmOp
	// reconciles. The secret Patch below would fail (NotFound) against a missing
	// namespace, leaving the chart without imagePullSecrets, so ensure it first.
	if err := r.ensureNamespace(ctx, targetNamespace); err != nil {
		return "", err
	}

	dst := &corev1.Secret{}
	dst.Name = combinedPullSecretName
	dst.Namespace = targetNamespace
	dst.Type = corev1.SecretTypeDockerConfigJson
	dst.Data = map[string][]byte{corev1.DockerConfigJsonKey: dockerCfg}
	if err := cc.ApplySecret(ctx, dst); err != nil {
		return "", err
	}
	return combinedPullSecretName, nil
}

// addSUSESettingsAuths populates an "auths" map with entries for every
// Settings-derived registry that has credentials configured: SUSE App
// Collection, SUSE Registry, and NVIDIA NGC. Hosts honor
// Settings.spec.registryEndpoints overrides for air-gap mirroring. Missing
// or partially-configured credential refs are silently skipped (matches the
// existing per-injector lenient policy).
//
// Used by:
//   - ensureCombinedPullSecret: appended after the component's own chart-repo
//     credentials for the local-cluster write path.
//   - buildSUSECombinedDockerConfig: sole source for the downstream-delivery
//     path, where there is no component-specific chartRepo context.
func (r *AIWorkloadReconciler) addSUSESettingsAuths(ctx context.Context, auths map[string]any) {
	var s aiplatformv1alpha1.Settings
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.OperatorNamespace, Name: operatorSettingsName}, &s); err != nil {
		return
	}

	appHost := defaultAppCollectionHost
	if s.Spec.RegistryEndpoints != nil && s.Spec.RegistryEndpoints.ApplicationCollection != "" {
		appHost = registryurl.Host(s.Spec.RegistryEndpoints.ApplicationCollection)
	}
	if u, p, ok, err := r.readRegistryCredentials(ctx, credentials.RegistryApplicationCollection, s.Spec.ApplicationCollection.UserSecretRef, s.Spec.ApplicationCollection.TokenSecretRef); err == nil && ok {
		auths[appHost] = dockerAuthEntry(u, p)
	}

	suseHost := defaultSUSERegistryHost
	if s.Spec.RegistryEndpoints != nil && s.Spec.RegistryEndpoints.SUSERegistry != "" {
		suseHost = registryurl.Host(s.Spec.RegistryEndpoints.SUSERegistry)
	}
	if u, p, ok, err := r.readRegistryCredentials(ctx, credentials.RegistrySUSERegistry, s.Spec.SUSERegistry.UserSecretRef, s.Spec.SUSERegistry.TokenSecretRef); err == nil && ok {
		auths[suseHost] = dockerAuthEntry(u, p)
	}

	// NVIDIA images come from nvcr.io (connected); registryEndpoints.nvidia is the chart-repo
	// OCI URL, not an image host, and air-gap redirection is a node-level concern.
	if u, p, ok, err := r.readRegistryCredentials(ctx, credentials.RegistryNvidia, s.Spec.Nvidia.UserSecretRef, s.Spec.Nvidia.TokenSecretRef); err == nil && ok {
		auths[defaultNvidiaHost] = dockerAuthEntry(u, p)
	}
}

// readRegistryCredentials resolves explicit Settings refs or well-known operator
// secrets and returns decoded username/token values.
func (r *AIWorkloadReconciler) readRegistryCredentials(
	ctx context.Context,
	registry credentials.Registry,
	explicitUser, explicitToken *aiplatformv1alpha1.SecretKeyRef,
) (user, token string, ok bool, err error) {
	userRef, tokenRef := credentials.EffectiveRefs(ctx, r.Client, r.OperatorNamespace, explicitUser, explicitToken, registry)
	return credentials.ReadPair(ctx, r.Client, r.OperatorNamespace, userRef, tokenRef)
}

// buildSUSECombinedDockerConfig returns the marshaled dockerconfigjson bytes
// for the suseInjector's combined pull secret, sourced entirely from Settings
// (no component-specific chartRepo context). Returns (nil, nil) when no
// Settings credentials are configured — callers should treat this as
// "nothing to deliver this round" and skip silently. Returns (nil, err)
// only on a hard error like JSON marshaling failure.
//
// This is the downstream-delivery sibling of ensureCombinedPullSecret: the
// suseInjector writes the secret locally during reconcile (with chart-repo
// auth merged in), then deliverPullSecrets needs to ship an equivalent
// payload to each target downstream cluster — minus the per-component
// chart-repo entry, since the pull-secret authenticates IMAGE pulls (not
// chart pulls) and the chart-repo host is not an image registry.
func (r *AIWorkloadReconciler) buildSUSECombinedDockerConfig(ctx context.Context) ([]byte, error) {
	auths := map[string]any{}
	r.addSUSESettingsAuths(ctx, auths)
	if len(auths) == 0 {
		return nil, nil
	}
	cfg, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		return nil, fmt.Errorf("marshal suse combined dockerconfigjson: %w", err)
	}
	return cfg, nil
}

// ensureNamespace makes sure the namespace exists. It uses Server-Side Apply
// (a write that bypasses the client cache) rather than a cached Get: the
// operator is not granted list/watch on namespaces, so a cached read would
// force controller-runtime to start a Namespace informer that fails to sync.
// This mirrors how the API layer ensures the workload namespace.
func (r *AIWorkloadReconciler) ensureNamespace(ctx context.Context, name string) error {
	ns := &corev1.Namespace{}
	ns.APIVersion = "v1"
	ns.Kind = "Namespace"
	ns.Name = name
	return r.Patch(ctx, ns, client.Apply, client.ForceOwnership, client.FieldOwner("aif-operator"))
}

// readSettingsSecretKey reads a single key from a Settings secret ref in the operator namespace.
func (r *AIWorkloadReconciler) readSettingsSecretKey(ctx context.Context, ref *aiplatformv1alpha1.SecretKeyRef) (string, error) {
	var secret corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.OperatorNamespace, Name: ref.Name}, &secret); err != nil {
		return "", err
	}
	val, ok := secret.Data[ref.Key]
	if !ok {
		return "", fmt.Errorf("key %q not found in secret %q", ref.Key, ref.Name)
	}
	return string(val), nil
}

const (
	// 53 = 63 (K8s DNS-1123 label max) − 10 bytes Helm reserves for generated
	// suffixes. Fleet validates spec.helm.releaseName against this.
	helmReleaseNameMax = 53 // Helm/Fleet reject release names longer than this.
	helmHashLen        = 6  // base36 suffix; 36^6 ≈ 2.2e9 distinct values, ample for collision avoidance.
)

// capReleaseName mirrors the dashboard's release-name capping: Helm/Fleet reject
// release names longer than 53 bytes, while the bundle (object) name may be up to
// 63. Append a short hash when truncating to avoid collisions on a shared prefix.
// The result is always a valid DNS-1123 label (no leading/trailing '-'), even
// for pathological inputs.
//
// PARITY IS LOAD-BEARING: the dashboard derives expected Helm release names with
// its TS capReleaseName (ui/pkg/aif-ui/utils/helm-release.ts) and matches them
// against the app.kubernetes.io/instance label THIS function's output produced.
// The two impls MUST stay byte-for-byte identical (FNV-1a/base36, cap 53, 6-char
// suffix); a divergence for names > 53 chars silently breaks pod attribution.
func capReleaseName(name string) string {
	if len(name) <= helmReleaseNameMax {
		return name
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	suffix := strconv.FormatUint(uint64(h.Sum32()), 36)
	// base36(uint32) is 1–7 chars; cap to helmHashLen. The length guard is
	// required: slicing a shorter suffix (e.g. "5") to [:helmHashLen] would panic.
	if len(suffix) > helmHashLen {
		suffix = suffix[:helmHashLen]
	}
	head := strings.Trim(name[:helmReleaseNameMax-len(suffix)-1], "-")
	if head == "" {
		return suffix
	}
	return head + "-" + suffix
}

// dockerAuthEntry builds the auth object for a single registry in a dockerconfigjson auths map.
func dockerAuthEntry(username, password string) map[string]any {
	return map[string]any{
		"auth":     base64.StdEncoding.EncodeToString([]byte(username + ":" + password)),
		"username": username,
		"password": password,
	}
}

// ensureFleetAuthSecret copies a basic-auth secret from srcNS into the given
// fleet workspace namespace so HelmOp can authenticate to the OCI chart registry.
func (r *AIWorkloadReconciler) ensureFleetAuthSecret(ctx context.Context, fleetNS, srcNS, secretName string) error {
	src := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: srcNS, Name: secretName}, src); err != nil {
		if errors.IsNotFound(err) {
			return nil // credentials not configured yet — HelmOp will fail with auth error until they are
		}
		return err
	}

	dst := &corev1.Secret{}
	dst.APIVersion = "v1"
	dst.Kind = "Secret"
	dst.Name = secretName
	dst.Namespace = fleetNS
	dst.Type = src.Type
	dst.Data = src.Data
	return r.Patch(ctx, dst, client.Apply, client.ForceOwnership, client.FieldOwner("aif-operator"))
}

// ensureBlueprintGitFile publishes a git file for one blueprint component.
func (r *AIWorkloadReconciler) ensureBlueprintGitFile(
	ctx context.Context,
	w *aiplatformv1alpha1.AIWorkload,
	c aiplatformv1alpha1.BlueprintComponent,
	bundleName string,
) (string, error) {
	repoInfo, err := r.resolveClusterRepo(ctx, c.ChartRepo)
	if err != nil {
		return "", fmt.Errorf("resolve repo %q: %w", c.ChartRepo, err)
	}

	// Git-backed ClusterRepos: publish an embedded-chart Fleet Bundle git file
	// rather than a HelmOp (which cannot pull from git).
	want := kindHelmOp
	if usesEmbeddedChart(w, c, repoInfo) {
		want = kindEmbeddedBundle
	}
	if err := r.ensureComponentKind(ctx, w, c, bundleName, want, true, r.embeddedValidator(ctx, w, c, bundleName, repoInfo, want)); err != nil {
		return "", err
	}
	if want == kindEmbeddedBundle {
		return r.ensureEmbeddedChartBundle(ctx, w, c, bundleName, repoInfo, true)
	}

	isOCI := strings.HasPrefix(repoInfo.URL, "oci://")
	helmSpec := map[string]any{
		"version": c.ChartVersion,
		// releaseName uses the chart name (not the full bundleName) so chart
		// sub-resources templated as `{{ .Release.Name }}-foo` fit under the
		// 63-char DNS-label limit. bundleName already includes the workload
		// name and component slug for uniqueness in fleet-default, so on long
		// blueprints the bundleName-derived release name burned all the chart's
		// remaining headroom — e.g. nvidia-blueprint-rag's `-etcd-headless`
		// (14 chars) tipped a 52-char release past 63 and Kubernetes rejected
		// the Service. Helm release names are unique per (cluster, namespace),
		// and Blueprint components are addressed by chart name, so the chart
		// name alone is the right level of granularity here. A component may
		// override this default via its ReleaseName (componentReleaseName).
		"releaseName": capReleaseName(componentReleaseName(c)),
		// Disable Fleet's ${ } value templating: we resolve all values ourselves,
		// and upstream charts legitimately use ${ } (e.g. OTel ${env:MY_POD_IP}),
		// which Fleet would otherwise mis-parse as a template function.
		"disablePreProcess": true,
		// See ensureBlueprintHelmOp for the takeOwnership rationale — same
		// "adopt operator-delivered pull secrets" need on the GitOps path.
		"takeOwnership": true,
	}
	setHelmChartSource(helmSpec, repoInfo.URL, c.ChartName, isOCI)

	// Load the blueprint component's own values BEFORE injecting pull secrets —
	// mirrors ensureBlueprintHelmOp. Omitting this dropped every component value
	// (including open-webui's global.tls) from the GitOps git file, so the chart
	// rendered with defaults and the open-webui Ingress got an empty TLS host.
	vals, err := resolveComponentValues(w, c)
	if err != nil {
		return "", fmt.Errorf("resolve component values for %s: %w", c.ChartName, err)
	}
	ns := componentNamespace(w, c)
	if err := r.injectComponentPullSecrets(ctx, w, c, repoInfo, ns, vals); err != nil {
		return "", fmt.Errorf("inject secrets for %s: %w", c.ChartName, err)
	}
	adaptPullSecretShapeForChart(c.ChartName, vals)
	if len(vals) > 0 {
		helmSpec["values"] = vals
	}
	valuesFrom := valuesFromSpec(c)
	if valuesFrom != nil {
		helmSpec["valuesFrom"] = valuesFrom
	}

	epoch := r.retryEpochValue(w)
	dependsOn := resolveDependsOn(w, c.DependsOn, r.fleetDependsOnMode(ctx))

	digest := perHelmOpRenderDigest(ComponentRenderInputs{
		ChartRepo:    c.ChartRepo,
		ChartName:    c.ChartName,
		ChartVersion: c.ChartVersion,
		ReleaseName:  digestReleaseName(c),
		Namespace:    ns,
		Vendor:       string(c.Vendor),
		ExtraVendors: extraVendorStrings(c.AdditionalPullSecretVendors),
		RepoURL:      repoInfo.URL,
		Targets:      w.Spec.TargetClusters,
		Values:       vals,
		DependsOn:    dependsOn,
		ValuesFrom:   valuesFrom,
	})

	localTargets, downstreamTargets := splitWorkloadTargets(w)
	pairs := []struct {
		namespace string
		targets   []any
	}{
		{namespace: "fleet-local", targets: localTargets},
		{namespace: "fleet-default", targets: downstreamTargets},
	}
	objects := make([]map[string]any, 0, len(pairs))
	for _, pair := range pairs {
		if len(pair.targets) == 0 {
			continue
		}
		if repoInfo.ClientSecret != "" {
			if err := r.ensureFleetAuthSecret(ctx, pair.namespace, repoInfo.ClientSecretNS, repoInfo.ClientSecret); err != nil {
				return "", fmt.Errorf("sync auth secret to %s: %w", pair.namespace, err)
			}
		}

		helmOpSpec := map[string]any{
			// defaultNamespace (not namespace): targets the release namespace without
			// forcing every resource into it. Fleet's strict `namespace` field rejects
			// any cluster-scoped resource (ClusterRole, CRD, webhook), which breaks
			// operator/CRD-bearing charts.
			"defaultNamespace": ns,
			"helm":             helmSpec,
			"targets":          pair.targets,
			"labels": map[string]any{
				renderDigestLabel: renderDigestLabelValue(digest),
				workloadUIDLabel:  string(w.UID),
			},
		}
		if repoInfo.ClientSecret != "" {
			helmOpSpec["helmSecretName"] = repoInfo.ClientSecret
		}
		// forceSyncGeneration lives at the HelmOp spec top level (not under spec.helm) —
		// Fleet's HelmOp schema declares spec.forceSyncGeneration. Omitted at epoch 0
		// (see renderForceSyncGeneration).
		if renderForceSyncGeneration(epoch) {
			helmOpSpec["forceSyncGeneration"] = epoch
		}
		if dependsOn != nil {
			helmOpSpec["dependsOn"] = dependsOn
		}
		objects = append(objects, map[string]any{
			"apiVersion": "fleet.cattle.io/v1alpha1",
			"kind":       "HelmOp",
			"metadata": map[string]any{
				"name":      bundleName,
				"namespace": pair.namespace,
				"labels": map[string]any{
					workloadUIDLabel: string(w.UID),
				},
			},
			"spec": helmOpSpec,
		})
	}
	if len(objects) == 0 {
		return "", fmt.Errorf("GitOps blueprint component %q has no target clusters", c.ChartName)
	}

	content, err := marshalGitResources(objects)
	if err != nil {
		return "", err
	}
	if err := r.publishBlueprintGitFile(ctx, w, bundleName, content); err != nil {
		return "", err
	}
	return digest, nil
}

func marshalGitResources(objects []map[string]any) (string, error) {
	documents := make([]string, 0, len(objects))
	for _, object := range objects {
		data, err := json.MarshalIndent(object, "", "  ")
		if err != nil {
			return "", err
		}
		documents = append(documents, string(data))
	}
	return strings.Join(documents, "\n---\n"), nil
}

func (r *AIWorkloadReconciler) publishBlueprintGitFile(ctx context.Context, w *aiplatformv1alpha1.AIWorkload, bundleName, content string) error {
	s, err := r.gitOpsSettings(ctx)
	if err != nil {
		return err
	}
	branch := s.Spec.Fleet.Branch
	if branch == "" {
		branch = "main"
	}
	publicationHash := gitManifestHash(s.Spec.Fleet.RepoURL + "\x00" + branch + "\x00" + content)
	if w.Annotations[gitFileHashAnnotation(bundleName)] == publicationHash {
		return nil
	}
	gc, err := r.gitOpsClient(ctx, s)
	if err != nil {
		return err
	}
	if err := r.raiseMinimumSafeVersion(ctx, w); err != nil {
		return err
	}
	r.gitWriteMu.Lock()
	defer r.gitWriteMu.Unlock()
	if _, err = gc.WriteFile(ctx, gitOpsFilePath(bundleName), content, "chore: deploy blueprint component "+bundleName); err != nil {
		return err
	}
	metav1.SetMetaDataAnnotation(&w.ObjectMeta, gitFileHashAnnotation(bundleName), publicationHash)
	return r.updateKeepingStatus(ctx, w)
}

// aggregateClusterStatuses derives ClusterStatuses from the component matrix by aggregating
// cells per clusterId to the WORST phase (reuses worstClusterPhase).
func aggregateClusterStatuses(cells []aiplatformv1alpha1.AIWorkloadComponentStatus) []aiplatformv1alpha1.AIWorkloadClusterStatus {
	clusterPhases := make(map[string]aiplatformv1alpha1.AIWorkloadClusterPhase)
	clusterMessages := make(map[string]string)

	for _, c := range cells {
		existing, seen := clusterPhases[c.ClusterID]
		if !seen {
			clusterPhases[c.ClusterID] = c.Phase
			if c.Phase == aiplatformv1alpha1.AIWorkloadClusterPhaseFailed {
				clusterMessages[c.ClusterID] = c.Message
			}
		} else {
			worst := worstClusterPhase(existing, c.Phase)
			clusterPhases[c.ClusterID] = worst
			if worst == aiplatformv1alpha1.AIWorkloadClusterPhaseFailed && c.Message != "" {
				clusterMessages[c.ClusterID] = c.Message
			}
		}
	}

	statuses := make([]aiplatformv1alpha1.AIWorkloadClusterStatus, 0, len(clusterPhases))
	for id, phase := range clusterPhases {
		statuses = append(statuses, aiplatformv1alpha1.AIWorkloadClusterStatus{
			ClusterID: id,
			Phase:     phase,
			Message:   clusterMessages[id],
		})
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].ClusterID < statuses[j].ClusterID })
	return statuses
}

// equalClusterStatuses compares two slices of cluster statuses for equality.
func equalClusterStatuses(a, b []aiplatformv1alpha1.AIWorkloadClusterStatus) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// worstClusterPhase returns the worse of two cluster phases: Failed > Pending > Running.
func worstClusterPhase(a, b aiplatformv1alpha1.AIWorkloadClusterPhase) aiplatformv1alpha1.AIWorkloadClusterPhase {
	rank := func(p aiplatformv1alpha1.AIWorkloadClusterPhase) int {
		switch p {
		case aiplatformv1alpha1.AIWorkloadClusterPhaseFailed:
			return 2
		case aiplatformv1alpha1.AIWorkloadClusterPhasePending:
			return 1
		default:
			return 0
		}
	}
	if rank(a) >= rank(b) {
		return a
	}
	return b
}

// resolveClusterRepo looks up a Rancher ClusterRepo by name and returns its URL and
// optional clientSecret name (stored in cattle-system by Rancher's catalog system).
func (r *AIWorkloadReconciler) resolveClusterRepo(ctx context.Context, repoName string) (clusterRepoInfo, error) {
	if builtinchart.IsRepo(repoName) {
		return clusterRepoInfo{Name: repoName, Kind: repoKindBuiltin}, nil
	}
	cr := &unstructured.Unstructured{}
	cr.SetGroupVersionKind(clusterRepoGVK)
	if err := r.Get(ctx, types.NamespacedName{Name: repoName}, cr); err != nil {
		if errors.IsNotFound(err) {
			return clusterRepoInfo{}, fmt.Errorf("%w: get ClusterRepo %q: %v", rancher.ErrClusterRepoNotReady, repoName, err)
		}
		return clusterRepoInfo{}, fmt.Errorf("get ClusterRepo %q: %w", repoName, err)
	}
	// spec.clientSecret is an object {name, namespace}, not a plain string.
	clientSecretName, _, _ := unstructured.NestedString(cr.Object, "spec", "clientSecret", "name")
	clientSecretNS, _, _ := unstructured.NestedString(cr.Object, "spec", "clientSecret", "namespace")
	if clientSecretNS == "" {
		clientSecretNS = "cattle-system"
	}
	info := clusterRepoInfo{Name: repoName, ClientSecret: clientSecretName, ClientSecretNS: clientSecretNS}
	// A custom (admin-defined) repo is out of the SUSE/NVIDIA pull-secret
	// machinery: its images must not be pulled with SUSE registry credentials.
	// It gets its own pull secret built from the repo's credentials instead
	// (customRepoInjector). The marker label is the single source of truth.
	info.Custom = cr.GetLabels()[credentials.CustomRepoLabel] == credentials.LabelValueTrue
	// spec.caBundle is format: byte, i.e. base64 in the API object.
	if ca, _, _ := unstructured.NestedString(cr.Object, "spec", "caBundle"); ca != "" {
		pem, err := base64.StdEncoding.DecodeString(ca)
		if err != nil {
			return clusterRepoInfo{}, fmt.Errorf("ClusterRepo %q spec.caBundle is not valid base64: %w", repoName, err)
		}
		info.CABundle = pem
	}
	info.InsecureSkipTLSVerify, _, _ = unstructured.NestedBool(cr.Object, "spec", "insecureSkipTLSVerify")

	url, _, _ := unstructured.NestedString(cr.Object, "spec", "url")
	if url == "" {
		url, _, _ = unstructured.NestedString(cr.Object, "spec", "ociRepo")
	}
	if url != "" {
		info.URL = url
		info.Kind = repoKindHTTP
		if strings.HasPrefix(url, "oci://") {
			info.Kind = repoKindOCI
		}
		info.InsecurePlainHTTP, _, _ = unstructured.NestedBool(cr.Object, "spec", "insecurePlainHttp")
		return info, nil
	}

	// Git-backed ClusterRepos (spec.gitRepo + spec.gitBranch) have no url/ociRepo.
	// Rancher indexes them; the operator reads the indexed Git commit directly
	// and republishes the chart as a self-contained Fleet Bundle.
	gitRepo, _, _ := unstructured.NestedString(cr.Object, "spec", "gitRepo")
	if gitRepo != "" {
		info.Kind = repoKindGit
		info.GitRepo = gitRepo
		info.GitBranch, _, _ = unstructured.NestedString(cr.Object, "spec", "gitBranch")
		// Rancher records the revision it cloned and indexed. A git-backed repo
		// tracks a branch, so the same chart version can change underneath us;
		// this is the only input that tells us it did.
		info.Commit, _, _ = unstructured.NestedString(cr.Object, "status", "commit")
		return info, nil
	}

	return clusterRepoInfo{}, fmt.Errorf("%w: ClusterRepo %q has no url, ociRepo, or gitRepo in spec", rancher.ErrClusterRepoNotReady, repoName)
}

// injectNvidiaPullSecretRefs writes the ngc-secret reference into both common
// pull-secret value paths used by NVIDIA charts. Merge rules:
//   - path absent → create with [ngc-secret]
//   - path present and ngc-secret already listed → leave unchanged
//   - path present with other entries → prepend ngc-secret
//   - path present with an unexpected shape → leave untouched (author intent)
//
// chartName gates the k8s-nim-operator shape; see the operator.image block.
func injectNvidiaPullSecretRefs(vals map[string]any, chartName string) {
	// Top-level k8s pod-spec shape: list of objects with {"name": ...}.
	// Covers Helm charts that respect the standard pod-spec convention at
	// the chart root.
	switch existing := vals["imagePullSecrets"].(type) {
	case nil:
		vals["imagePullSecrets"] = []any{map[string]any{"name": nvidiaImagePullSecretName}}
	case []any:
		if !containsObjectNamed(existing, nvidiaImagePullSecretName) {
			vals["imagePullSecrets"] = append([]any{map[string]any{"name": nvidiaImagePullSecretName}}, existing...)
		}
	}

	// NIM workload chart shape: image.pullSecrets is a flat string list
	// nested under the chart's "image" map. Conservative: only create the
	// parent map if values["image"] is absent or already a map; if it's
	// something unexpected (string, list, etc.), leave it alone to honor
	// the chart author's intent.
	injectFlatPullSecretList(vals, "image", "pullSecrets")

	// k8s-nim-operator chart shape: operator.image.pullSecrets is a flat
	// string list nested two levels deep (operator -> image -> pullSecrets).
	// Other NVIDIA charts use operator.image as a scalar image name (the GPU
	// Operator and Network Operator default it to "gpu-operator" /
	// "network-operator" and build "<repository>/<image>:<version>"). Creating
	// operator.image as a map there shadows that default, and the chart renders
	// "nvcr.io/nvidia/map[pullSecrets:[ngc-secret]]:<version>". So the missing
	// maps are created only for the k8s-nim-operator chart; any chart whose
	// values already carry operator.image as a map still gets the entry.
	injectNestedFlatPullSecretList(vals, "operator", "image", "pullSecrets", path.Base(chartName) == nimOperatorChartName)

	// Scalar name shape: some NVIDIA charts read a single string that names the
	// pull secret to wire into pod specs, rather than a list.
	injectNgcImagePullSecretName(vals)
}

// nvidiaNgcImagePullSecretNameKey is the scalar value key some NVIDIA charts read
// to name the image pull secret wired into their pod specs. Its default is the
// empty string, which renders a pod-level imagePullSecrets entry with an empty
// name. A non-empty pod-level entry suppresses the ServiceAccount admission
// controller's pull-secret injection (it fills only an empty list), so the empty
// default cannot be rescued by the service-account merge and must be set here.
// Unlike the object-shaped keys, this key is only ever a scalar string across the
// surveyed charts, so setting it blindly is safe.
const nvidiaNgcImagePullSecretNameKey = "ngcImagePullSecretName"

// nimOperatorChartName is the k8s-nim-operator chart, the one NVIDIA chart that
// reads its operator pull secrets from operator.image.pullSecrets.
const nimOperatorChartName = "k8s-nim-operator"

// injectNgcImagePullSecretName sets the scalar pull-secret name at both the top
// level and under global, since charts read one or the other (see
// setScalarSecretName for the per-key rule). global is created when absent but
// left alone if present with a non-map shape.
func injectNgcImagePullSecretName(vals map[string]any) {
	setScalarSecretName(vals, nvidiaNgcImagePullSecretNameKey)

	switch global := vals["global"].(type) {
	case nil:
		vals["global"] = map[string]any{nvidiaNgcImagePullSecretNameKey: nvidiaImagePullSecretName}
	case map[string]any:
		setScalarSecretName(global, nvidiaNgcImagePullSecretNameKey)
	}
}

// setScalarSecretName sets m[key] to the ngc-secret name when the key is absent
// or an empty string (the chart default the injector cannot see), honors a
// non-empty string override, and leaves any non-string value untouched.
func setScalarSecretName(m map[string]any, key string) {
	switch existing := m[key].(type) {
	case nil:
		m[key] = nvidiaImagePullSecretName
	case string:
		if existing == "" {
			m[key] = nvidiaImagePullSecretName
		}
	}
}

// injectFlatPullSecretList adds nvidiaImagePullSecretName to a flat string
// list at vals[topKey][listKey], creating the parent map if absent. If the
// parent at vals[topKey] exists but isn't a map, the function returns without
// changes (preserves author intent for unexpected shapes).
func injectFlatPullSecretList(vals map[string]any, topKey, listKey string) {
	topRaw, present := vals[topKey]
	if !present {
		vals[topKey] = map[string]any{listKey: []any{nvidiaImagePullSecretName}}
		return
	}
	top, ok := topRaw.(map[string]any)
	if !ok {
		return
	}
	switch existing := top[listKey].(type) {
	case nil:
		top[listKey] = []any{nvidiaImagePullSecretName}
	case []any:
		if !containsString(existing, nvidiaImagePullSecretName) {
			top[listKey] = append([]any{nvidiaImagePullSecretName}, existing...)
		}
	}
}

// injectNestedFlatPullSecretList walks vals[topKey][midKey][listKey]. When
// createMissing is true, absent intermediate maps are created; otherwise an
// absent intermediate leaves vals unchanged. If any intermediate value exists
// but isn't a map, the function returns without changes (preserves author
// intent).
func injectNestedFlatPullSecretList(vals map[string]any, topKey, midKey, listKey string, createMissing bool) {
	topRaw, present := vals[topKey]
	if !present {
		if createMissing {
			vals[topKey] = map[string]any{midKey: map[string]any{listKey: []any{nvidiaImagePullSecretName}}}
		}
		return
	}
	top, ok := topRaw.(map[string]any)
	if !ok {
		return
	}
	midRaw, midPresent := top[midKey]
	if !midPresent {
		if createMissing {
			top[midKey] = map[string]any{listKey: []any{nvidiaImagePullSecretName}}
		}
		return
	}
	mid, ok := midRaw.(map[string]any)
	if !ok {
		return
	}
	switch existing := mid[listKey].(type) {
	case nil:
		mid[listKey] = []any{nvidiaImagePullSecretName}
	case []any:
		if !containsString(existing, nvidiaImagePullSecretName) {
			mid[listKey] = append([]any{nvidiaImagePullSecretName}, existing...)
		}
	}
}

func containsObjectNamed(list []any, name string) bool {
	for _, item := range list {
		if obj, ok := item.(map[string]any); ok && obj["name"] == name {
			return true
		}
	}
	return false
}

func containsString(list []any, s string) bool {
	for _, item := range list {
		if v, ok := item.(string); ok && v == s {
			return true
		}
	}
	return false
}

// disableChartSecretCreation sets vals[key] = {create: false, name: <name>}
// to instruct charts that conditionally template a Secret (NVIDIA convention:
// {{- if .Values.<key>.create -}}) to skip rendering it, while still telling
// the chart which existing Secret name to wire into pod specs. The operator's
// pre-delivered Secret then survives the install/upgrade unmangled.
//
// Merge rules:
//   - vals[key] absent or wrong shape → replace with {create:false, name}
//   - vals[key] is a map → set create=false; set name when it is absent, null, or
//     an empty string (the chart default the injector cannot see), honor a
//     non-empty author name, and leave any non-string value untouched. An empty
//     name renders imagePullSecrets: [{name:""}] and defeats the operator-delivered
//     Secret — the exact 403 this guards against. Kept in sync with the UI copy's
//     disableNvidiaChartSecrets (ui/pkg/aif-ui/services/fleet-bundle.ts).
func disableChartSecretCreation(vals map[string]any, key, name string) {
	existing, ok := vals[key].(map[string]any)
	if !ok {
		vals[key] = map[string]any{"create": false, "name": name}
		return
	}
	existing["create"] = false
	switch v := existing["name"].(type) {
	case nil: // absent key or explicit null
		existing["name"] = name
	case string:
		if v == "" {
			existing["name"] = name
		}
	}
}

// componentNamespace returns the namespace a blueprint component deploys into:
// the component's own TargetNamespace when set, else the workload's TargetNamespace.
func componentNamespace(w *aiplatformv1alpha1.AIWorkload, c aiplatformv1alpha1.BlueprintComponent) string {
	if c.TargetNamespace != "" {
		return c.TargetNamespace
	}
	return w.Spec.TargetNamespace
}

// componentReleaseName returns the Helm release name for a blueprint component:
// the component's own ReleaseName when set, else the chart name (the historical
// default). Callers pass the result through capReleaseName, so an over-long
// override is still truncated to a valid release name.
func componentReleaseName(c aiplatformv1alpha1.BlueprintComponent) string {
	if c.ReleaseName != "" {
		return c.ReleaseName
	}
	return c.ChartName
}

// digestReleaseName is the release name written to a HelmOp's spec when the
// component overrides it, "" for the chart-name default. The render digest
// hashes it: a HelmOp whose release name changed is a new render, and the
// dependency hold must wait for Fleet to apply it.
func digestReleaseName(c aiplatformv1alpha1.BlueprintComponent) string {
	if c.ReleaseName == "" {
		return ""
	}
	return capReleaseName(c.ReleaseName)
}

// buildComponentMatrix returns one sorted (component, cluster) cell per desired HelmOp key,
// render-gated on the parent Bundle. A missing BundleDeployment for an expected cluster yields
// a Pending cell (never absent). held maps the "<namespace>/<name>" of components paused in
// Fleet (see verifyBundleVersions) to the message their cells carry instead of the last status
// their agents reported; such cells stay Pending unless they report a failure.
func (r *AIWorkloadReconciler) buildComponentMatrix(
	ctx context.Context,
	w *aiplatformv1alpha1.AIWorkload,
	keys []HelmOpKey,
	expectedDigests map[string]string,
	held map[string]string,
) ([]aiplatformv1alpha1.AIWorkloadComponentStatus, error) {
	cells := []aiplatformv1alpha1.AIWorkloadComponentStatus{}
	epoch := r.retryEpochValue(w)
	resolvedClusters := map[string]string{}
	for _, k := range keys {
		b, err := r.getBundle(ctx, k.Namespace, k.Name)
		if err != nil {
			return nil, err
		}
		current := bundleRenderCurrent(b, expectedDigests[k.Namespace+"/"+k.Name])

		bdList := &unstructured.UnstructuredList{}
		bdList.SetGroupVersionKind(schema.GroupVersionKind{
			Group: "fleet.cattle.io", Version: "v1alpha1", Kind: "BundleDeploymentList",
		})
		// Scope by BOTH bundle-name and bundle-namespace: a mixed local+downstream workload has
		// the same bundle name in fleet-local and fleet-default, so name alone would match the
		// other parent's BundleDeployments — producing duplicate (component,cluster) cells and
		// cross-parent render gating.
		if err := r.List(ctx, bdList, client.MatchingLabels{
			"fleet.cattle.io/bundle-name":      k.Name,
			"fleet.cattle.io/bundle-namespace": k.Namespace,
		}); err != nil {
			return nil, err
		}

		// Track which expected cluster IDs have existing BundleDeployments.
		seenClusters := make(map[string]bool)
		for i := range bdList.Items {
			bd := &bdList.Items[i]
			// Key by management cluster ID so the cell matches the expected
			// IDs from spec.targetClusters below.
			clusterID, err := r.bundleDeploymentClusterID(ctx, bd, resolvedClusters)
			if err != nil {
				return nil, err
			}
			if clusterID == "" {
				continue
			}
			seenClusters[clusterID] = true
			phase := matrixCellPhase(bd, current)
			msg := ""
			switch phase {
			case aiplatformv1alpha1.AIWorkloadClusterPhaseFailed:
				msg, _, _ = unstructured.NestedString(bd.Object, "status", "display", "message")
			case aiplatformv1alpha1.AIWorkloadClusterPhasePending:
				msg = pendingFailureMessage(bd, current)
			}
			if heldMsg, ok := held[k.Namespace+"/"+k.Name]; ok && phase != aiplatformv1alpha1.AIWorkloadClusterPhaseFailed {
				phase, msg = aiplatformv1alpha1.AIWorkloadClusterPhasePending, heldMsg
			}
			rev, _, _ := unstructured.NestedString(bd.Object, "status", "appliedDeploymentID")
			cells = append(cells, aiplatformv1alpha1.AIWorkloadComponentStatus{
				ComponentName: k.ComponentChartName, ReleaseName: k.ReleaseName, ClusterID: clusterID, Phase: phase,
				Revision: rev, Message: truncateMessage(msg),
			})
		}

		// Determine expected cluster IDs for this key based on namespace and TargetClusters.
		expectedClusters := []string{}
		if k.Namespace == "fleet-local" {
			// fleet-local → expected = the "local" entry if present in TargetClusters
			for _, id := range w.Spec.TargetClusters {
				if id == "local" {
					expectedClusters = append(expectedClusters, id)
					break
				}
			}
		} else if k.Namespace == "fleet-default" {
			// fleet-default → expected = the non-"local" entries of TargetClusters
			for _, id := range w.Spec.TargetClusters {
				if id != "local" {
					expectedClusters = append(expectedClusters, id)
				}
			}
		}

		// For each expected cluster not seen, check if Accepted=False is terminal.
		// If Bundle doesn't exist AND HelmOp has terminal Accepted=False, emit Failed.
		for _, expectedID := range expectedClusters {
			if !seenClusters[expectedID] {
				cellPhase := aiplatformv1alpha1.AIWorkloadClusterPhasePending
				cellMsg := ""
				if b == nil {
					// No Bundle exists: check if HelmOp has terminal Accepted=False.
					ho, err := r.getHelmOpIn(ctx, k.Namespace, k.Name)
					if err != nil {
						return nil, err
					}
					if ho != nil {
						// Find baseline for this HelmOp UID.
						var baseline *aiplatformv1alpha1.RenderBaseline
						for i := range w.Status.RenderBaselines {
							if w.Status.RenderBaselines[i].HelmOpUID == string(ho.GetUID()) {
								baseline = &w.Status.RenderBaselines[i]
								break
							}
						}
						digest := expectedDigests[k.Namespace+"/"+k.Name]
						if acceptedFalseTerminal(ho, baseline, digest, epoch, ho.GetGeneration()) {
							cellPhase = aiplatformv1alpha1.AIWorkloadClusterPhaseFailed
							cellMsg = acceptedConditionMessage(ho)
						}
					}
				}
				cells = append(cells, aiplatformv1alpha1.AIWorkloadComponentStatus{
					ComponentName: k.ComponentChartName,
					ReleaseName:   k.ReleaseName,
					ClusterID:     expectedID,
					Phase:         cellPhase,
					Message:       truncateMessage(cellMsg),
				})
			}
		}
	}
	sort.Slice(cells, func(i, j int) bool {
		if cells[i].ComponentName != cells[j].ComponentName {
			return cells[i].ComponentName < cells[j].ComponentName
		}
		return cells[i].ClusterID < cells[j].ClusterID
	})
	return cells, nil
}

// truncateMessage caps a Fleet message to 1 KiB for status storage.
func truncateMessage(s string) string {
	const max = 1024
	if len(s) > max {
		return s[:max]
	}
	return s
}

// phaseFromCells derives the top-level phase from matrix cells (reuses derivePhase semantics).
func phaseFromCells(cells []aiplatformv1alpha1.AIWorkloadComponentStatus) aiplatformv1alpha1.AIWorkloadPhase {
	statuses := make([]aiplatformv1alpha1.AIWorkloadClusterStatus, len(cells))
	for i, c := range cells {
		statuses[i] = aiplatformv1alpha1.AIWorkloadClusterStatus{ClusterID: c.ClusterID, Phase: c.Phase}
	}
	return derivePhase(statuses)
}

// equalComponentStatuses compares two slices of component statuses for equality.
func equalComponentStatuses(a, b []aiplatformv1alpha1.AIWorkloadComponentStatus) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// cleanupStaleHelmOps removes HelmOps/Bundles (or git files) no longer desired, discovered by
// the workload-uid owner label so a mid-cleanup crash self-heals. (namespace,name) identities
// throughout. legacy are the unlabelled GitOps Bundles backfillOwnerLabels returned.
func (r *AIWorkloadReconciler) cleanupStaleHelmOps(ctx context.Context, w *aiplatformv1alpha1.AIWorkload, desired []HelmOpKey, legacy map[string][]unstructured.Unstructured) error {
	desiredSet := map[string]bool{}
	// One published file holds a name's objects for every workspace, so it is
	// removed only when the name is desired in none (the render already
	// rewrote it without the stale workspace's object).
	desiredNames := map[string]bool{}
	for _, k := range desired {
		desiredSet[k.Namespace+"/"+k.Name] = true
		desiredNames[k.Name] = true
	}

	removed := map[string]bool{}
	removeFile := func(name string) error {
		if desiredNames[name] || removed[name] {
			return nil
		}
		removed[name] = true
		return r.removeGitFile(ctx, w, name)
	}

	// Discover actual HelmOps by owner label across both fleet namespaces.
	for _, ns := range fleetNamespaces {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: "fleet.cattle.io", Version: "v1alpha1", Kind: "HelmOpList"})
		if err := r.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{workloadUIDLabel: string(w.UID)}); err != nil {
			return err
		}
		for i := range list.Items {
			name := list.Items[i].GetName()
			if desiredSet[ns+"/"+name] {
				continue
			}
			switch w.Spec.DeployStrategy {
			case aiplatformv1alpha1.AIWorkloadDeployGitOps:
				if err := removeFile(name); err != nil {
					return err
				}
			default:
				// Delete only this (ns, name) — NOT the same name in the other fleet namespace,
				// which for a mixed local+downstream workload is a still-desired deployment.
				if err := r.deleteHelmOpIn(ctx, ns, name); err != nil {
					return err
				}
				if err := r.deleteBundleIn(ctx, ns, name); err != nil {
					return err
				}
			}
		}

		// Components rendered as embedded-chart Bundles (git-backed charts, and
		// any component with a Kustomize overlay) have no HelmOp to discover, so
		// find their Bundles by the same owner label. Fleet's HelmOp-generated
		// Bundles carry it too (copied from spec.labels); isOperatorBundle skips them.
		bundles := &unstructured.UnstructuredList{}
		bundles.SetGroupVersionKind(schema.GroupVersionKind{Group: "fleet.cattle.io", Version: "v1alpha1", Kind: "BundleList"})
		if err := r.List(ctx, bundles, client.InNamespace(ns), client.MatchingLabels{workloadUIDLabel: string(w.UID)}); err != nil {
			return err
		}
		candidates := append(legacy[ns], bundles.Items...)
		for i := range candidates {
			b := &candidates[i]
			if !isOperatorBundle(b) || desiredSet[ns+"/"+b.GetName()] {
				continue
			}
			if w.Spec.DeployStrategy == aiplatformv1alpha1.AIWorkloadDeployGitOps {
				if err := removeFile(b.GetName()); err != nil {
					return err
				}
				continue
			}
			if err := r.deleteBundleIn(ctx, ns, b.GetName()); err != nil {
				return err
			}
		}
	}
	return nil
}

// backfillOwnerLabels adds the owner label to HelmOps and embedded-chart Bundles
// named in FleetBundleNames that an earlier release wrote without it. In GitOps
// mode such a Bundle is left alone (the GitRepo would revert a patch; the next
// render republishes it labelled) and returned per namespace, so cleanup can
// still remove its file. Candidates are found by listing objects without the
// owner label (Bundles: those carrying the render-digest label every embedded
// Bundle has), so a fully labelled workload costs four Lists and no Gets.
func (r *AIWorkloadReconciler) backfillOwnerLabels(ctx context.Context, w *aiplatformv1alpha1.AIWorkload) (map[string][]unstructured.Unstructured, error) {
	if len(w.Spec.FleetBundleNames) == 0 {
		return nil, nil
	}
	gitOps := w.Spec.DeployStrategy == aiplatformv1alpha1.AIWorkloadDeployGitOps
	selectors := map[string]string{
		"HelmOpList": "!" + workloadUIDLabel,
		"BundleList": renderDigestLabel + ",!" + workloadUIDLabel,
	}
	legacy := map[string][]unstructured.Unstructured{}
	for _, ns := range fleetNamespaces {
		for _, kind := range []string{"HelmOpList", "BundleList"} {
			sel, err := labels.Parse(selectors[kind])
			if err != nil {
				return nil, err
			}
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(schema.GroupVersionKind{Group: "fleet.cattle.io", Version: "v1alpha1", Kind: kind})
			if err := r.List(ctx, list, client.InNamespace(ns), client.MatchingLabelsSelector{Selector: sel}); err != nil {
				return nil, err
			}
			for i := range list.Items {
				obj := &list.Items[i]
				if !slices.Contains(w.Spec.FleetBundleNames, obj.GetName()) {
					continue
				}
				if kind == "BundleList" {
					if !isOperatorBundle(obj) {
						continue
					}
					if gitOps {
						legacy[ns] = append(legacy[ns], *obj)
						continue
					}
				}
				if err := r.patchOwnerLabel(ctx, obj, w); err != nil {
					return nil, err
				}
			}
		}
	}
	return legacy, nil
}

// patchOwnerLabel adds the owner label with a metadata merge patch rather than
// an Update: the shipped role lets the operator patch HelmOps but not update them.
func (r *AIWorkloadReconciler) patchOwnerLabel(ctx context.Context, obj *unstructured.Unstructured, w *aiplatformv1alpha1.AIWorkload) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]string{workloadUIDLabel: string(w.UID)}}})
	if err != nil {
		return err
	}
	if err := r.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("label %s %s/%s with its owner: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
	}
	return nil
}

// getHelmOpIn fetches a HelmOp in a specific namespace, returning (nil,nil) when absent.
func (r *AIWorkloadReconciler) getHelmOpIn(ctx context.Context, ns, name string) (*unstructured.Unstructured, error) {
	ho := &unstructured.Unstructured{}
	ho.SetGroupVersionKind(helmOpGVK)
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, ho); err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return ho, nil
}

// collectDesiredHelmOpUIDs fetches the UID of each desired HelmOp key that currently exists,
// returning a set (map[string]bool) for use with pruneRenderBaselines.
func (r *AIWorkloadReconciler) collectDesiredHelmOpUIDs(ctx context.Context, keys []HelmOpKey) map[string]bool {
	uids := make(map[string]bool)
	for _, k := range keys {
		ho, err := r.getHelmOpIn(ctx, k.Namespace, k.Name)
		if err != nil || ho == nil {
			continue
		}
		uids[string(ho.GetUID())] = true
	}
	return uids
}

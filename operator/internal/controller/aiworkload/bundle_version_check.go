package aiworkload

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
)

const (
	// bundleVersionResyncAnnotation records, on a HelmOp, the operator's
	// requests for Fleet to regenerate a Bundle that lost its chart version.
	// Value: "<HelmOp generation>:<attempt>:<unix time of the attempt>", so a
	// new HelmOp generation starts a fresh budget and attempts can be spaced.
	bundleVersionResyncAnnotation = "ai-factory.suse.com/bundle-version-resync"
	// bundleVersionResyncFieldManager owns only the resync annotation. It is
	// distinct from the server-side apply manager, so re-applying the HelmOp
	// neither removes the annotation nor changes the HelmOp spec.
	bundleVersionResyncFieldManager = "aif-operator-bundle-version-resync"

	maxBundleVersionResyncs = 5
	// bundleVersionResyncInterval is the minimum time between two attempts for
	// the same HelmOp. The annotation change itself wakes the workload again
	// immediately, so without it the budget would be spent within a second.
	bundleVersionResyncInterval = 10 * time.Second

	conditionTypeBundleVersionMismatch = "BundleVersionMismatch"
	reasonBundleVersionMissing         = "BundleVersionMissing"
	reasonNoMissingBundleVersions      = "NoMissingBundleVersions"
	reasonBundleVersionRepairPending   = "BundleVersionRepairPending"
	reasonUnpinnedChartDeployed        = "UnpinnedChartDeployed"
)

// bundleVersionResync runs verifyBundleVersions for workloads whose HelmOps the
// operator applies itself (FleetBundle). GitOps HelmOps are applied by Fleet
// from the published repository, so the check, and any condition an earlier
// strategy left, does not apply to them. A failed read is logged and the check
// tried again later, so it never keeps the rest of the reconcile from running.
// It returns how soon to look again, and the held components for the
// component matrix (see verifyBundleVersions).
func (r *AIWorkloadReconciler) bundleVersionResync(ctx context.Context, w *aiplatformv1alpha1.AIWorkload, keys []HelmOpKey) (time.Duration, map[string]string) {
	if w.Spec.DeployStrategy != aiplatformv1alpha1.AIWorkloadDeployFleetBundle {
		meta.RemoveStatusCondition(&w.Status.Conditions, conditionTypeBundleVersionMismatch)
		return 0, nil
	}
	wait, held, err := r.verifyBundleVersions(ctx, w, keys)
	if err != nil {
		log.FromContext(ctx).Error(err, "could not check the chart versions of Fleet Bundles; trying again later")
		return bundleVersionResyncInterval, nil
	}
	return wait, held
}

// bundleVersion classifies a HelmOp-generated Bundle by its chart version.
type bundleVersion int

const (
	// bundleVersionOK: the Bundle carries a version, or there is nothing to judge.
	bundleVersionOK bundleVersion = iota
	// bundleVersionMissing: the Bundle lost the pinned version, but no agent has
	// applied it yet, so regenerating it is a repair.
	bundleVersionMissing
	// bundleVersionCatchingUp: Fleet is rolling out a change the operator
	// already made: it has not regenerated the Bundle since the HelmOp's
	// forceSyncGeneration changed, or a Retry approved restoring the pin and
	// the BundleDeployments have not been updated yet.
	bundleVersionCatchingUp
	// bundleVersionUnpinnedApplied: an agent applied a deployment without a
	// version, so the cluster may run a newer chart than the pin, and Fleet
	// deploying the pin would downgrade it.
	bundleVersionUnpinnedApplied
)

// helmOpBundleVersion reads the HelmOp ns/name of w and the Bundle Fleet
// generated from it, and classifies the chart version the Bundle and its
// BundleDeployments carry. It also returns the HelmOp (nil when absent or
// owned by another workload) and its pinned version.
func (r *AIWorkloadReconciler) helmOpBundleVersion(ctx context.Context, w *aiplatformv1alpha1.AIWorkload, ns, name string) (bundleVersion, *unstructured.Unstructured, string, error) {
	ho, err := r.getHelmOpIn(ctx, ns, name)
	if err != nil {
		return bundleVersionOK, nil, "", err
	}
	if ho == nil || ho.GetLabels()[workloadUIDLabel] != string(w.UID) {
		return bundleVersionOK, nil, "", nil // absent, or a HelmOp this workload does not own
	}
	pinned, _, _ := unstructured.NestedString(ho.Object, "spec", "helm", "version")
	if pinned == "" {
		return bundleVersionOK, ho, "", nil // unpinned by design
	}
	b, err := r.getBundle(ctx, ns, name)
	if err != nil {
		return bundleVersionOK, ho, pinned, err
	}
	if b == nil {
		return bundleVersionOK, ho, pinned, nil
	}
	if _, generated, _ := unstructured.NestedFieldNoCopy(b.Object, "spec", "helmOpOptions"); !generated {
		return bundleVersionOK, ho, pinned, nil // not a HelmOp-generated Bundle
	}
	// Only a missing version is judged. While Fleet applies a version change it
	// writes the Bundle before the HelmOp status, so a differing version is
	// usually a change in progress. A HelmOp the operator paused is judged too:
	// pausing makes Fleet regenerate the Bundle with the pin, while the paused
	// BundleDeployments keep the deployment the agent applied.
	got, _, _ := unstructured.NestedString(b.Object, "spec", "helm", "version")
	paused, _, _ := unstructured.NestedBool(ho.Object, "spec", "paused")
	if got != "" && !paused {
		return bundleVersionOK, ho, pinned, nil
	}
	applied, appliedAt, err := r.unpinnedChartApplied(ctx, ns, name)
	if err != nil {
		return bundleVersionOK, ho, pinned, err
	}
	if applied {
		// A Retry after that deployment approves restoring the pin.
		if r.retryEpochValue(w) > appliedAt {
			return bundleVersionCatchingUp, ho, pinned, nil
		}
		return bundleVersionUnpinnedApplied, ho, pinned, nil
	}
	if got != "" {
		return bundleVersionOK, ho, pinned, nil
	}
	if forceSyncGeneration(ho) != forceSyncGeneration(b) {
		return bundleVersionCatchingUp, ho, pinned, nil
	}
	return bundleVersionMissing, ho, pinned, nil
}

// unpinnedChartApplied reports whether an agent applied a deployment of the
// Bundle ns/name that carried no chart version, and the highest
// forceSyncGeneration among such deployments.
func (r *AIWorkloadReconciler) unpinnedChartApplied(ctx context.Context, ns, name string) (bool, int64, error) {
	bds, err := r.listBundleDeployments(ctx, ns, name)
	if err != nil {
		return false, 0, err
	}
	found := false
	var at int64
	for i := range bds {
		desired, _, _ := unstructured.NestedString(bds[i].Object, "spec", "deploymentID")
		applied, _, _ := unstructured.NestedString(bds[i].Object, "status", "appliedDeploymentID")
		version, _, _ := unstructured.NestedString(bds[i].Object, "spec", "options", "helm", "version")
		if desired == "" || applied != desired || version != "" {
			continue
		}
		g, _, _ := unstructured.NestedInt64(bds[i].Object, "spec", "options", "forceSyncGeneration")
		if !found || g > at {
			at = g
		}
		found = true
	}
	return found, at, nil
}

func forceSyncGeneration(u *unstructured.Unstructured) int64 {
	g, _, _ := unstructured.NestedInt64(u.Object, "spec", "forceSyncGeneration")
	return g
}

// holdHelmOp reports whether the HelmOp ns/name must be paused in Fleet: an
// agent applied its Bundle without a chart version, and Fleet deploying the
// pin, which it does whenever it regenerates the Bundle (after any HelmOp
// change, or a Fleet restart), would downgrade the chart. Paused, the
// BundleDeployments keep that deployment and changes are only staged. A Retry
// approves the downgrade: a retry epoch past that deployment's
// forceSyncGeneration releases the hold.
func (r *AIWorkloadReconciler) holdHelmOp(ctx context.Context, w *aiplatformv1alpha1.AIWorkload, ns, name string) (bool, error) {
	state, _, _, err := r.helmOpBundleVersion(ctx, w, ns, name)
	return state == bundleVersionUnpinnedApplied, err
}

// verifyBundleVersions looks for Bundles that Fleet generated without the
// chart version their HelmOp pins. Fleet writes such a Bundle when it
// reconciles a HelmOp with a stale cached status; the agent then installs the
// newest chart instead of the pinned one, and Fleet keeps that Bundle until
// the HelmOp changes again.
//
// Before an agent has applied such a Bundle, the operator repairs it: it
// changes an annotation on the HelmOp, which makes Fleet reconcile the HelmOp
// and regenerate the Bundle, while the HelmOp spec and generation stay
// untouched. Attempts are spaced by bundleVersionResyncInterval and bounded
// per HelmOp generation; while they run the BundleVersionMismatch condition
// reports the repair as pending, and once spent it and a Warning event report
// the affected Bundles.
//
// Once an agent has applied it, the cluster may run a newer chart than the
// pin and a repair would downgrade it, so the HelmOp is paused in Fleet (see
// holdHelmOp) and the condition and a Warning event ask for a Retry to
// approve the downgrade.
// It returns how soon to look again (0: no need), and the held components by
// "<namespace>/<name>" with the message their component cells carry: paused,
// the agent stops reporting their status, so the last one reported would be
// misleading.
func (r *AIWorkloadReconciler) verifyBundleVersions(ctx context.Context, w *aiplatformv1alpha1.AIWorkload, keys []HelmOpKey) (time.Duration, map[string]string, error) {
	now := r.clock()
	var wait time.Duration
	var stuck, held []string
	heldCells := map[string]string{}
	for _, k := range keys {
		state, ho, pinned, err := r.helmOpBundleVersion(ctx, w, k.Namespace, k.Name)
		if err != nil {
			return 0, nil, err
		}
		ref := fmt.Sprintf("%s/%s (pinned %q)", k.Namespace, k.Name, pinned)
		switch state {
		case bundleVersionOK:
			continue
		case bundleVersionCatchingUp:
			wait = shorterWait(wait, bundleVersionResyncInterval)
			continue
		case bundleVersionUnpinnedApplied:
			held = append(held, ref)
			heldCells[k.Namespace+"/"+k.Name] = fmt.Sprintf(
				"Paused in Fleet: this cluster may run a newer chart than the pinned %q, and its status is not updated while paused. "+
					"Retry the workload to restore the pinned version.", pinned)
			continue
		}

		attempt, last := resyncState(ho)
		if attempt >= maxBundleVersionResyncs {
			stuck = append(stuck, ref)
			continue
		}
		if attempt > 0 {
			if left := bundleVersionResyncInterval - now.Sub(last); left > 0 {
				wait = shorterWait(wait, left)
				continue
			}
		}
		value := fmt.Sprintf("%d:%d:%d", ho.GetGeneration(), attempt+1, now.Unix())
		if err := r.setResyncAnnotation(ctx, ho, value); err != nil {
			return 0, nil, err
		}
		log.FromContext(ctx).Info("Fleet Bundle has no chart version; asking Fleet to regenerate it",
			"namespace", k.Namespace, "name", k.Name, "pinnedVersion", pinned, "attempt", attempt+1)
		wait = shorterWait(wait, bundleVersionResyncInterval)
	}

	var msgs []string
	reason := ""
	if len(held) > 0 {
		reason = reasonUnpinnedChartDeployed
		msgs = append(msgs, fmt.Sprintf(
			"The agent installed these components from Fleet Bundles without a chart version: %s. "+
				"The cluster may run a newer chart than the blueprint pins, and restoring the pin is a downgrade, "+
				"so the operator pauses these components in Fleet and deploys changes made to them only after a Retry. "+
				"Retry the workload to restore the pinned versions.",
			strings.Join(held, "; ")))
	}
	if len(stuck) > 0 {
		if reason == "" {
			reason = reasonBundleVersionMissing
		}
		msgs = append(msgs, fmt.Sprintf(
			"Fleet left these Bundles without a chart version after %d attempts to regenerate them: %s. "+
				"The agent may install a newer chart than the blueprint pins.",
			maxBundleVersionResyncs, strings.Join(stuck, "; ")))
	}
	switch {
	case reason != "":
		msg := truncateForCondition(strings.Join(msgs, " "))
		if c := meta.FindStatusCondition(w.Status.Conditions, conditionTypeBundleVersionMismatch); c == nil || c.Status != metav1.ConditionTrue || c.Message != msg {
			r.event(w, corev1.EventTypeWarning, reason, "%s", msg)
		}
		setCondition(&w.Status.Conditions, conditionTypeBundleVersionMismatch, metav1.ConditionTrue, reason, msg, w.Generation)
	case wait > 0:
		setCondition(&w.Status.Conditions, conditionTypeBundleVersionMismatch, metav1.ConditionTrue, reasonBundleVersionRepairPending,
			"Fleet is regenerating Bundles of this workload that are missing their chart version.", w.Generation)
	default:
		setCondition(&w.Status.Conditions, conditionTypeBundleVersionMismatch, metav1.ConditionFalse, reasonNoMissingBundleVersions,
			"No Fleet Bundle of this workload is missing its chart version.", w.Generation)
	}
	return wait, heldCells, nil
}

// shorterWait returns the shorter of two delays, treating 0 as "none".
func shorterWait(a, b time.Duration) time.Duration {
	if a == 0 || b < a {
		return b
	}
	return a
}

// resyncState returns the attempts made for the HelmOp's current generation
// and when the last one was made; a value for another generation, or one that
// does not parse, counts as no attempt.
func resyncState(ho *unstructured.Unstructured) (int, time.Time) {
	parts := strings.Split(ho.GetAnnotations()[bundleVersionResyncAnnotation], ":")
	if len(parts) != 3 || parts[0] != strconv.FormatInt(ho.GetGeneration(), 10) {
		return 0, time.Time{}
	}
	attempt, err := strconv.Atoi(parts[1])
	if err != nil || attempt < 0 {
		return 0, time.Time{}
	}
	at, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return 0, time.Time{}
	}
	return attempt, time.Unix(at, 0)
}

func (r *AIWorkloadReconciler) setResyncAnnotation(ctx context.Context, ho *unstructured.Unstructured, value string) error {
	body := &unstructured.Unstructured{Object: map[string]any{}}
	body.SetAnnotations(map[string]string{bundleVersionResyncAnnotation: value})
	patch, err := json.Marshal(body.Object)
	if err != nil {
		return err
	}
	if err := r.Patch(ctx, ho, client.RawPatch(types.MergePatchType, patch), client.FieldOwner(bundleVersionResyncFieldManager)); err != nil {
		return fmt.Errorf("annotate HelmOp %s/%s for a Bundle resync: %w", ho.GetNamespace(), ho.GetName(), err)
	}
	return nil
}

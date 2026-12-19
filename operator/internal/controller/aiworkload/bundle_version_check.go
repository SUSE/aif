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
)

// bundleVersionResync runs verifyBundleVersions for workloads whose HelmOps the
// operator applies itself (FleetBundle). GitOps HelmOps are applied by Fleet
// from the published repository, so the check, and any condition an earlier
// strategy left, does not apply to them. It returns how soon to look again.
func (r *AIWorkloadReconciler) bundleVersionResync(ctx context.Context, w *aiplatformv1alpha1.AIWorkload, keys []HelmOpKey) (time.Duration, error) {
	if w.Spec.DeployStrategy != aiplatformv1alpha1.AIWorkloadDeployFleetBundle {
		meta.RemoveStatusCondition(&w.Status.Conditions, conditionTypeBundleVersionMismatch)
		return 0, nil
	}
	return r.verifyBundleVersions(ctx, w, keys)
}

// verifyBundleVersions looks for Bundles that Fleet generated without a chart
// version although their HelmOp resolved one (status.version). Fleet writes
// such a Bundle when it reconciles a HelmOp with a stale cached status; the
// agent then installs the newest chart instead of the pinned one, and Fleet
// keeps that Bundle until the HelmOp changes again.
//
// Only a missing version is acted on. While Fleet applies a version change it
// writes the Bundle before the HelmOp status, so the two briefly differ; asking
// Fleet to reconcile then could make it copy the old status back into the
// Bundle.
//
// To repair a Bundle it changes an annotation on the HelmOp: Fleet reconciles
// HelmOps on annotation changes and regenerates the Bundle from the current
// status, while the HelmOp spec and generation stay untouched. Attempts are
// spaced by bundleVersionResyncInterval and bounded per HelmOp generation;
// once spent, the BundleVersionMismatch condition and a Warning event report
// the affected Bundles. It returns how soon to look again (0: no need).
func (r *AIWorkloadReconciler) verifyBundleVersions(ctx context.Context, w *aiplatformv1alpha1.AIWorkload, keys []HelmOpKey) (time.Duration, error) {
	now := r.clock()
	var wait time.Duration
	var stuck []string
	for _, k := range keys {
		ho, err := r.getHelmOpIn(ctx, k.Namespace, k.Name)
		if err != nil {
			return 0, err
		}
		if ho == nil || ho.GetLabels()[workloadUIDLabel] != string(w.UID) {
			continue // absent, or a HelmOp this workload does not own
		}
		want, _, _ := unstructured.NestedString(ho.Object, "status", "version")
		if want == "" {
			continue // Fleet has not resolved a version yet
		}
		b, err := r.getBundle(ctx, k.Namespace, k.Name)
		if err != nil {
			return 0, err
		}
		if b == nil {
			continue
		}
		if _, generated, _ := unstructured.NestedFieldNoCopy(b.Object, "spec", "helmOpOptions"); !generated {
			continue // not a HelmOp-generated Bundle
		}
		if got, _, _ := unstructured.NestedString(b.Object, "spec", "helm", "version"); got != "" {
			continue
		}

		attempt, last := resyncState(ho)
		if attempt >= maxBundleVersionResyncs {
			stuck = append(stuck, fmt.Sprintf("%s/%s (expected %q)", k.Namespace, k.Name, want))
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
			return 0, err
		}
		log.FromContext(ctx).Info("Fleet Bundle has no chart version; asking Fleet to regenerate it",
			"namespace", k.Namespace, "name", k.Name, "helmOpVersion", want, "attempt", attempt+1)
		wait = shorterWait(wait, bundleVersionResyncInterval)
	}

	switch {
	case len(stuck) > 0:
		msg := truncateForCondition(fmt.Sprintf(
			"Fleet left these Bundles without a chart version after %d attempts to regenerate them: %s. "+
				"The agent may have installed a newer chart than the blueprint pins.",
			maxBundleVersionResyncs, strings.Join(stuck, "; ")))
		if c := meta.FindStatusCondition(w.Status.Conditions, conditionTypeBundleVersionMismatch); c == nil || c.Status != metav1.ConditionTrue || c.Message != msg {
			r.event(w, corev1.EventTypeWarning, reasonBundleVersionMissing, "%s", msg)
		}
		setCondition(&w.Status.Conditions, conditionTypeBundleVersionMismatch, metav1.ConditionTrue, reasonBundleVersionMissing, msg, w.Generation)
	case wait == 0:
		setCondition(&w.Status.Conditions, conditionTypeBundleVersionMismatch, metav1.ConditionFalse, reasonNoMissingBundleVersions,
			"No Fleet Bundle of this workload is missing its chart version.", w.Generation)
	}
	return wait, nil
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

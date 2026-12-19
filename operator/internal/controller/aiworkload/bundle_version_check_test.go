package aiworkload

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
)

const (
	bvcLocal   = "fleet-local"
	bvcDefault = "fleet-default"
	bvcName    = "wl-chart"
	bvcUID     = "wl-uid"
	bvcPinned  = "1.0.2"
	bvcNewer   = "2.0.0"
)

var bvcNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

// bvcHelmOp describes one HelmOp and the Bundle Fleet generated from it.
type bvcHelmOp struct {
	ns            string
	statusVersion string
	// bundleVersion is the Bundle's spec.helm.version; nil means no Bundle.
	bundleVersion *string
	resync        string
	// owner is the HelmOp's workload UID label; empty means bvcUID.
	owner string
	// plainBundle marks a Bundle that was not generated from a HelmOp.
	plainBundle bool
}

type bvcFixture struct {
	r        *AIWorkloadReconciler
	c        client.Client
	w        *aiplatformv1alpha1.AIWorkload
	recorder *record.FakeRecorder
	keys     []HelmOpKey
}

func newBVCFixture(t *testing.T, helmOps ...bvcHelmOp) *bvcFixture {
	t.Helper()
	scheme := clusterRepoErrorScheme(t)
	addBundleScheme(scheme)
	w := newBlueprintWorkload(bvcNow)
	w.UID = bvcUID

	objs := []client.Object{w}
	keys := make([]HelmOpKey, 0, len(helmOps))
	for _, h := range helmOps {
		owner := h.owner
		if owner == "" {
			owner = bvcUID
		}
		ho := &unstructured.Unstructured{}
		ho.SetGroupVersionKind(helmOpGVK)
		ho.SetNamespace(h.ns)
		ho.SetName(bvcName)
		ho.SetGeneration(3)
		ho.SetLabels(map[string]string{workloadUIDLabel: owner})
		if h.resync != "" {
			ho.SetAnnotations(map[string]string{bundleVersionResyncAnnotation: h.resync})
		}
		_ = unstructured.SetNestedField(ho.Object, bvcPinned, "spec", "helm", "version")
		if h.statusVersion != "" {
			_ = unstructured.SetNestedField(ho.Object, h.statusVersion, "status", "version")
		}
		objs = append(objs, ho)
		if h.bundleVersion != nil {
			b := &unstructured.Unstructured{}
			b.SetGroupVersionKind(bundleGVK)
			b.SetNamespace(h.ns)
			b.SetName(bvcName)
			_ = unstructured.SetNestedField(b.Object, *h.bundleVersion, "spec", "helm", "version")
			if !h.plainBundle {
				_ = unstructured.SetNestedMap(b.Object, map[string]any{}, "spec", "helmOpOptions")
			}
			objs = append(objs, b)
		}
		keys = append(keys, HelmOpKey{Namespace: h.ns, Name: bvcName})
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	recorder := record.NewFakeRecorder(10)
	r := &AIWorkloadReconciler{Client: c, Scheme: scheme, Recorder: recorder, now: func() time.Time { return bvcNow }}
	return &bvcFixture{r: r, c: c, w: w, recorder: recorder, keys: keys}
}

func (f *bvcFixture) verify(t *testing.T) time.Duration {
	t.Helper()
	wait, err := f.r.verifyBundleVersions(context.Background(), f.w, f.keys)
	if err != nil {
		t.Fatalf("verifyBundleVersions: %v", err)
	}
	return wait
}

func (f *bvcFixture) resync(t *testing.T, ns string) string {
	t.Helper()
	ho := &unstructured.Unstructured{}
	ho.SetGroupVersionKind(helmOpGVK)
	if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: bvcName}, ho); err != nil {
		t.Fatalf("get HelmOp %s/%s: %v", ns, bvcName, err)
	}
	return ho.GetAnnotations()[bundleVersionResyncAnnotation]
}

func (f *bvcFixture) condition() *metav1.Condition {
	return meta.FindStatusCondition(f.w.Status.Conditions, conditionTypeBundleVersionMismatch)
}

func (f *bvcFixture) events() []string {
	var out []string
	for {
		select {
		case e := <-f.recorder.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func strPtr(s string) *string { return &s }

// resyncAt renders a resync annotation for generation 3 at bvcNow - ago.
func resyncAt(attempt int, ago time.Duration) string {
	return fmt.Sprintf("3:%d:%d", attempt, bvcNow.Add(-ago).Unix())
}

// The Fleet race leaves the Bundle without a chart version while the HelmOp
// reports the pinned one; the check must nudge Fleet and come back later.
func TestVerifyBundleVersions_EmptyBundleVersionNudgesFleet(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr("")})
	if wait := f.verify(t); wait != bundleVersionResyncInterval {
		t.Fatalf("wait = %v, want %v", wait, bundleVersionResyncInterval)
	}
	if got, want := f.resync(t, bvcLocal), resyncAt(1, 0); got != want {
		t.Fatalf("resync annotation = %q, want %q", got, want)
	}
	if cond := f.condition(); cond != nil && cond.Status == metav1.ConditionTrue {
		t.Fatalf("condition must not be raised while retries remain: %+v", cond)
	}
}

// While Fleet applies a version change it writes the Bundle before the
// HelmOp status, so both versions are briefly set and differ. Nudging then
// can make Fleet copy the old status back into the Bundle; only a missing
// version is acted on.
func TestVerifyBundleVersions_DifferingVersionsLeftToFleet(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcNewer, bundleVersion: strPtr(bvcPinned)})
	if wait := f.verify(t); wait != 0 {
		t.Fatalf("wait = %v, want no requeue", wait)
	}
	if got := f.resync(t, bvcLocal); got != "" {
		t.Fatalf("resync annotation = %q, want none", got)
	}
	if cond := f.condition(); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Fatalf("condition = %+v, want False", cond)
	}
}

func TestVerifyBundleVersions_MatchingBundleLeftAlone(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(bvcPinned)})
	if wait := f.verify(t); wait != 0 {
		t.Fatalf("wait = %v, want no requeue", wait)
	}
	if got := f.resync(t, bvcLocal); got != "" {
		t.Fatalf("resync annotation = %q, want none", got)
	}
	if cond := f.condition(); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Fatalf("condition = %+v, want False", cond)
	}
}

func TestVerifyBundleVersions_SkipsWhatItCannotJudge(t *testing.T) {
	for name, h := range map[string]bvcHelmOp{
		"no status version":          {ns: bvcLocal, bundleVersion: strPtr("")},
		"no bundle":                  {ns: bvcLocal, statusVersion: bvcPinned},
		"bundle not from a HelmOp":   {ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(""), plainBundle: true},
		"HelmOp of another workload": {ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(""), owner: "other-uid"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBVCFixture(t, h)
			if wait := f.verify(t); wait != 0 {
				t.Fatalf("wait = %v, want no requeue", wait)
			}
			if got := f.resync(t, bvcLocal); got != h.resync {
				t.Fatalf("resync annotation = %q, want it unchanged", got)
			}
		})
	}
}

// The operator's own annotation change wakes the workload again at once, so
// attempts must be spaced in time rather than by reconcile.
func TestVerifyBundleVersions_AttemptsAreSpaced(t *testing.T) {
	recent := resyncAt(1, 3*time.Second)
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(""), resync: recent})
	if wait := f.verify(t); wait != bundleVersionResyncInterval-3*time.Second {
		t.Fatalf("wait = %v, want the rest of the interval", wait)
	}
	if got := f.resync(t, bvcLocal); got != recent {
		t.Fatalf("resync annotation = %q, want it unchanged inside the interval", got)
	}

	f = newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(""), resync: resyncAt(1, bundleVersionResyncInterval)})
	f.verify(t)
	if got, want := f.resync(t, bvcLocal), resyncAt(2, 0); got != want {
		t.Fatalf("resync annotation = %q, want %q once the interval passed", got, want)
	}
}

func TestVerifyBundleVersions_RetriesAreBoundedAndReported(t *testing.T) {
	spent := resyncAt(maxBundleVersionResyncs, time.Minute)
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(""), resync: spent})
	if wait := f.verify(t); wait != 0 {
		t.Fatalf("wait = %v, want no requeue once the budget is spent", wait)
	}
	if got := f.resync(t, bvcLocal); got != spent {
		t.Fatalf("resync annotation = %q, want it unchanged", got)
	}
	cond := f.condition()
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("condition = %+v, want True", cond)
	}
	if !strings.Contains(cond.Message, bvcLocal+"/"+bvcName) || !strings.Contains(cond.Message, strconv.Quote(bvcPinned)) {
		t.Fatalf("condition message %q must name the Bundle and the expected version", cond.Message)
	}
	if ev := f.events(); len(ev) != 1 || !strings.HasPrefix(ev[0], "Warning "+reasonBundleVersionMissing) {
		t.Fatalf("events = %v, want one %s warning", ev, reasonBundleVersionMissing)
	}
	f.verify(t)
	if ev := f.events(); len(ev) != 0 {
		t.Fatalf("events = %v, want no repeat while the condition is unchanged", ev)
	}
}

func TestVerifyBundleVersions_ConditionClearsOnceRepaired(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(bvcPinned)})
	setCondition(&f.w.Status.Conditions, conditionTypeBundleVersionMismatch, metav1.ConditionTrue, reasonBundleVersionMissing, "stale", f.w.Generation)
	f.verify(t)
	if cond := f.condition(); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Fatalf("condition = %+v, want False after the Bundle was repaired", cond)
	}
}

// A new HelmOp generation (e.g. a version change) gets a fresh retry budget.
func TestVerifyBundleVersions_NewGenerationResetsBudget(t *testing.T) {
	old := fmt.Sprintf("2:%d:%d", maxBundleVersionResyncs, bvcNow.Unix())
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(""), resync: old})
	if wait := f.verify(t); wait != bundleVersionResyncInterval {
		t.Fatalf("wait = %v, want %v", wait, bundleVersionResyncInterval)
	}
	if got, want := f.resync(t, bvcLocal), resyncAt(1, 0); got != want {
		t.Fatalf("resync annotation = %q, want %q", got, want)
	}
}

// A workload targeting local and downstream clusters has one HelmOp per Fleet
// workspace; each is judged on its own, and the condition names the stuck one.
func TestVerifyBundleVersions_JudgesEachHelmOp(t *testing.T) {
	f := newBVCFixture(t,
		bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr("")},
		bvcHelmOp{ns: bvcDefault, statusVersion: bvcPinned, bundleVersion: strPtr(""), resync: resyncAt(maxBundleVersionResyncs, time.Minute)},
	)
	if wait := f.verify(t); wait != bundleVersionResyncInterval {
		t.Fatalf("wait = %v, want %v for the HelmOp still being retried", wait, bundleVersionResyncInterval)
	}
	if got, want := f.resync(t, bvcLocal), resyncAt(1, 0); got != want {
		t.Fatalf("%s resync annotation = %q, want %q", bvcLocal, got, want)
	}
	if got, want := f.resync(t, bvcDefault), resyncAt(maxBundleVersionResyncs, time.Minute); got != want {
		t.Fatalf("%s resync annotation = %q, want it unchanged", bvcDefault, got)
	}
	cond := f.condition()
	if cond == nil || cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, bvcDefault+"/"+bvcName) || strings.Contains(cond.Message, bvcLocal+"/") {
		t.Fatalf("condition = %+v, want True naming only the %s HelmOp", cond, bvcDefault)
	}
}

// GitOps HelmOps are applied by Fleet from the repository, so the check does
// not run there and any condition from an earlier strategy is dropped.
func TestBundleVersionResync_OnlyForFleetBundle(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr("")})
	f.w.Spec.DeployStrategy = aiplatformv1alpha1.AIWorkloadDeployGitOps
	setCondition(&f.w.Status.Conditions, conditionTypeBundleVersionMismatch, metav1.ConditionTrue, reasonBundleVersionMissing, "stale", f.w.Generation)
	wait, err := f.r.bundleVersionResync(context.Background(), f.w, f.keys)
	if err != nil || wait != 0 {
		t.Fatalf("bundleVersionResync = %v, %v; want 0, nil", wait, err)
	}
	if got := f.resync(t, bvcLocal); got != "" {
		t.Fatalf("resync annotation = %q, want none for GitOps", got)
	}
	if cond := f.condition(); cond != nil {
		t.Fatalf("condition = %+v, want it removed", cond)
	}
}

// The FleetBundle reconcile runs the check after applying the HelmOps and
// comes back when it had to nudge Fleet.
func TestReconcileBlueprintStatus_NudgesFleetForEmptyBundleVersion(t *testing.T) {
	scheme := clusterRepoErrorScheme(t)
	addBundleScheme(scheme)
	w := newBlueprintWorkload(time.Now())
	w.UID = bvcUID
	bp := gitBlueprintCR("web")
	repo := &unstructured.Unstructured{}
	repo.SetGroupVersionKind(clusterRepoGVK)
	repo.SetName("web")
	_ = unstructured.SetNestedField(repo.Object, "oci://charts.example.com/charts", "spec", "url")

	name := blueprintBundleName(w.Name, "app")
	ho := &unstructured.Unstructured{}
	ho.SetGroupVersionKind(helmOpGVK)
	ho.SetNamespace(bvcLocal)
	ho.SetName(name)
	_ = unstructured.SetNestedField(ho.Object, "1.0.0", "status", "version")
	b := &unstructured.Unstructured{}
	b.SetGroupVersionKind(bundleGVK)
	b.SetNamespace(bvcLocal)
	b.SetName(name)
	_ = unstructured.SetNestedField(b.Object, "", "spec", "helm", "version")
	_ = unstructured.SetNestedMap(b.Object, map[string]any{}, "spec", "helmOpOptions")

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w, bp, repo, ho, b).Build()
	r := &AIWorkloadReconciler{Client: c, Scheme: scheme}
	res, _, err := r.reconcileBlueprintStatus(context.Background(), w)
	if err != nil {
		t.Fatalf("reconcileBlueprintStatus: %v", err)
	}
	if res.RequeueAfter != bundleVersionResyncInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, bundleVersionResyncInterval)
	}
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(helmOpGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: bvcLocal, Name: name}, got); err != nil {
		t.Fatalf("get HelmOp: %v", err)
	}
	if v := got.GetAnnotations()[bundleVersionResyncAnnotation]; !strings.Contains(v, ":1:") {
		t.Fatalf("resync annotation = %q, want a first attempt", v)
	}
}

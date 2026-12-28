package aiworkload

import (
	"context"
	"errors"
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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
)

const (
	bvcLocal   = "fleet-local"
	bvcDefault = "fleet-default"
	bvcName    = "wl-chart"
	bvcUID     = "wl-uid"
	bvcPinned  = "1.0.2"
	bvcNewer   = "2.0.0"

	bvcBundleNameLabel      = "fleet.cattle.io/bundle-name"
	bvcBundleNamespaceLabel = "fleet.cattle.io/bundle-namespace"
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
	// unpinned marks a HelmOp without spec.helm.version.
	unpinned bool
	// fsg and bundleFSG are the HelmOp's and the Bundle's forceSyncGeneration.
	fsg, bundleFSG int64
	// paused marks a HelmOp the operator paused in Fleet.
	paused bool
	// epoch is the workload's retry epoch.
	epoch int64
	// bds are the BundleDeployments of the Bundle.
	bds []bvcBD
}

// bvcBD is a BundleDeployment: the chart version the agent was told to install
// and whether it has applied that deployment.
type bvcBD struct {
	version string
	applied bool
	// fresh marks a BundleDeployment Fleet has not assigned a deployment yet.
	fresh bool
	// fsg is the forceSyncGeneration of the deployment.
	fsg int64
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
		if !h.unpinned {
			_ = unstructured.SetNestedField(ho.Object, bvcPinned, "spec", "helm", "version")
		}
		if h.fsg != 0 {
			_ = unstructured.SetNestedField(ho.Object, h.fsg, "spec", "forceSyncGeneration")
		}
		if h.paused {
			_ = unstructured.SetNestedField(ho.Object, true, "spec", "paused")
		}
		w.Annotations = setRetryEpoch(w.Annotations, h.epoch)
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
			if h.bundleFSG != 0 {
				_ = unstructured.SetNestedField(b.Object, h.bundleFSG, "spec", "forceSyncGeneration")
			}
			objs = append(objs, b)
		}
		for i, d := range h.bds {
			objs = append(objs, bvcBundleDeployment(h.ns, bvcName, i, d))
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
	wait, _, err := f.r.verifyBundleVersions(context.Background(), f.w, f.keys)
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

// bvcBundleDeployment renders BundleDeployment i of the Bundle ns/name.
func bvcBundleDeployment(ns, name string, i int, d bvcBD) *unstructured.Unstructured {
	bd := &unstructured.Unstructured{}
	bd.SetGroupVersionKind(bundleDeploymentGVK)
	bd.SetNamespace(fmt.Sprintf("cluster-%s-%d", ns, i))
	bd.SetName(name)
	bd.SetLabels(map[string]string{
		bvcBundleNameLabel:      name,
		bvcBundleNamespaceLabel: ns,
	})
	if d.fresh {
		return bd
	}
	_ = unstructured.SetNestedField(bd.Object, "s-new", "spec", "deploymentID")
	if d.version != "" {
		_ = unstructured.SetNestedField(bd.Object, d.version, "spec", "options", "helm", "version")
	}
	if d.fsg != 0 {
		_ = unstructured.SetNestedField(bd.Object, d.fsg, "spec", "options", "forceSyncGeneration")
	}
	applied := "s-old"
	if d.applied {
		applied = "s-new"
	}
	_ = unstructured.SetNestedField(bd.Object, applied, "status", "appliedDeploymentID")
	return bd
}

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
	if cond := f.condition(); cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != reasonBundleVersionRepairPending {
		t.Fatalf("condition = %+v, want True/%s while the repair is pending", cond, reasonBundleVersionRepairPending)
	}
	if ev := f.events(); len(ev) != 0 {
		t.Fatalf("events = %v, want none while the repair is pending", ev)
	}
}

// Fleet may not have resolved status.version yet, or keep it empty; the
// pinned spec.helm.version is what the Bundle must carry, and a nudge makes
// Fleet resolve it again.
func TestVerifyBundleVersions_NudgesWithoutStatusVersion(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, bundleVersion: strPtr("")})
	if wait := f.verify(t); wait != bundleVersionResyncInterval {
		t.Fatalf("wait = %v, want %v", wait, bundleVersionResyncInterval)
	}
	if got, want := f.resync(t, bvcLocal), resyncAt(1, 0); got != want {
		t.Fatalf("resync annotation = %q, want %q", got, want)
	}
}

// Until an agent has applied the Bundle without a version, the cluster still
// runs the pinned (or no) chart, so regenerating the Bundle is a repair.
func TestVerifyBundleVersions_RepairsBeforeTheAgentApplies(t *testing.T) {
	for name, bds := range map[string][]bvcBD{
		"not applied yet":          {{version: "", applied: false}},
		"no deployment yet":        {{fresh: true}},
		"agent still on the pin":   {{version: bvcPinned, applied: true}},
		"one of two not yet there": {{version: bvcPinned, applied: true}, {version: "", applied: false}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(""), bds: bds})
			f.verify(t)
			if got, want := f.resync(t, bvcLocal), resyncAt(1, 0); got != want {
				t.Fatalf("resync annotation = %q, want %q", got, want)
			}
		})
	}
}

// Once an agent applied the Bundle without a version it may run a newer chart
// than the pin, and regenerating the Bundle would downgrade it. The operator
// leaves it alone and reports it until a Retry approves the downgrade.
func TestVerifyBundleVersions_UnpinnedChartAppliedIsHeldAndReported(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(""),
		bds: []bvcBD{{version: bvcPinned, applied: true}, {version: "", applied: true}}})
	if wait := f.verify(t); wait != 0 {
		t.Fatalf("wait = %v, want no requeue while held", wait)
	}
	if got := f.resync(t, bvcLocal); got != "" {
		t.Fatalf("resync annotation = %q, want none: regenerating would downgrade", got)
	}
	cond := f.condition()
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != reasonUnpinnedChartDeployed {
		t.Fatalf("condition = %+v, want True/%s", cond, reasonUnpinnedChartDeployed)
	}
	for _, want := range []string{bvcLocal + "/" + bvcName, strconv.Quote(bvcPinned), "downgrade", "Retry"} {
		if !strings.Contains(cond.Message, want) {
			t.Fatalf("condition message %q must contain %q", cond.Message, want)
		}
	}
	if ev := f.events(); len(ev) != 1 || !strings.HasPrefix(ev[0], "Warning "+reasonUnpinnedChartDeployed) {
		t.Fatalf("events = %v, want one %s warning", ev, reasonUnpinnedChartDeployed)
	}
	f.verify(t)
	if ev := f.events(); len(ev) != 0 {
		t.Fatalf("events = %v, want no repeat while the condition is unchanged", ev)
	}
}

// The HelmOp carries a forceSyncGeneration Fleet has not copied into the
// Bundle yet: the regeneration is under way, so nothing is nudged, and the
// workload looks again later.
func TestVerifyBundleVersions_WaitsWhileFleetCatchesUp(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(""), fsg: 2, bundleFSG: 1, epoch: 2,
		bds: []bvcBD{{version: "", applied: false, fsg: 1}}})
	if wait := f.verify(t); wait != bundleVersionResyncInterval {
		t.Fatalf("wait = %v, want %v", wait, bundleVersionResyncInterval)
	}
	if got := f.resync(t, bvcLocal); got != "" {
		t.Fatalf("resync annotation = %q, want none", got)
	}
	if cond := f.condition(); cond == nil || cond.Reason != reasonBundleVersionRepairPending {
		t.Fatalf("condition = %+v, want %s", cond, reasonBundleVersionRepairPending)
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
		"HelmOp without a pin":       {ns: bvcLocal, bundleVersion: strPtr(""), unpinned: true},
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
	if wait, _ := f.r.bundleVersionResync(context.Background(), f.w, f.keys); wait != 0 {
		t.Fatalf("bundleVersionResync = %v, want 0", wait)
	}
	if got := f.resync(t, bvcLocal); got != "" {
		t.Fatalf("resync annotation = %q, want none for GitOps", got)
	}
	if cond := f.condition(); cond != nil {
		t.Fatalf("condition = %+v, want it removed", cond)
	}
}

// A failed read must not stop the reconcile (Ready and the component matrix
// come after the check); the check is tried again later.
func TestBundleVersionResync_ReadErrorRetriesLater(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr("")})
	f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == bundleGVK.Kind {
				return errors.New("boom")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if wait, _ := f.r.bundleVersionResync(context.Background(), f.w, f.keys); wait != bundleVersionResyncInterval {
		t.Fatalf("wait = %v, want %v to try again", wait, bundleVersionResyncInterval)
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

// Once an agent applied a Bundle without a chart version, Fleet regenerating
// the Bundle with the pin (after any HelmOp change, or a Fleet restart)
// downgrades the chart the cluster may run. The component's HelmOp is paused
// in Fleet, so changes, including the user's, are staged but not deployed,
// until a Retry approves the downgrade.
func TestEnsureBlueprintHelmOp_PausesComponentRunningAnUnpinnedChart(t *testing.T) {
	e := newHelmOpDepsEnv(t, true)
	c := depComponent()
	c.DependsOn = nil
	name := blueprintBundleName(e.w.Name, c.ChartName)
	e.render(t, c)

	b := &unstructured.Unstructured{}
	b.SetGroupVersionKind(bundleGVK)
	b.SetNamespace(bvcLocal)
	b.SetName(name)
	_ = unstructured.SetNestedField(b.Object, "", "spec", "helm", "version")
	_ = unstructured.SetNestedMap(b.Object, map[string]any{}, "spec", "helmOpOptions")
	for _, o := range []client.Object{b, bvcBundleDeployment(bvcLocal, name, 0, bvcBD{applied: true})} {
		if err := e.c.Create(context.Background(), o); err != nil {
			t.Fatalf("create %s: %v", o.GetObjectKind().GroupVersionKind().Kind, err)
		}
	}
	rendered := func() (string, int64, bool) {
		t.Helper()
		ho, ok := fleetObject(t, e.c, helmOpGVK.Kind, name)
		if !ok {
			t.Fatal("HelmOp not rendered")
		}
		v, _, _ := unstructured.NestedString(ho.Object, "spec", "helm", "version")
		g, _, _ := unstructured.NestedInt64(ho.Object, "spec", "forceSyncGeneration")
		p, _, _ := unstructured.NestedBool(ho.Object, "spec", "paused")
		return v, g, p
	}

	c.ChartVersion = bvcNewer
	e.render(t, c)
	if v, g, p := rendered(); v != bvcNewer || g != 0 || !p {
		t.Fatalf("held HelmOp = version %q, forceSyncGeneration %d, paused %v; want the change staged while paused (%s, 0, true)", v, g, p, bvcNewer)
	}

	e.w.Annotations = setRetryEpoch(e.w.Annotations, 1)
	e.render(t, c)
	if v, g, p := rendered(); v != bvcNewer || g != 1 || p {
		t.Fatalf("after Retry HelmOp = version %q, forceSyncGeneration %d, paused %v; want %s, 1, false", v, g, p, bvcNewer)
	}
}

// A Retry past the HelmOp's forceSyncGeneration approves the downgrade: the
// component is no longer reported as held, and the check looks again once the
// HelmOp has been applied.
func TestVerifyBundleVersions_RetryApprovesTheDowngrade(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(bvcPinned), paused: true, epoch: 1,
		bds: []bvcBD{{version: "", applied: true}}})
	if wait := f.verify(t); wait != bundleVersionResyncInterval {
		t.Fatalf("wait = %v, want %v", wait, bundleVersionResyncInterval)
	}
	if got := f.resync(t, bvcLocal); got != "" {
		t.Fatalf("resync annotation = %q, want none", got)
	}
	if cond := f.condition(); cond == nil || cond.Reason != reasonBundleVersionRepairPending {
		t.Fatalf("condition = %+v, want %s", cond, reasonBundleVersionRepairPending)
	}
	if ev := f.events(); len(ev) != 0 {
		t.Fatalf("events = %v, want none once approved", ev)
	}
}

// A Retry made before the unpinned chart was applied does not approve its
// downgrade: the deployment that installed it already carries that epoch.
func TestVerifyBundleVersions_EarlierRetryDoesNotApprove(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(""), fsg: 1, bundleFSG: 1, epoch: 1,
		bds: []bvcBD{{version: "", applied: true, fsg: 1}}})
	f.verify(t)
	if cond := f.condition(); cond == nil || cond.Reason != reasonUnpinnedChartDeployed {
		t.Fatalf("condition = %+v, want %s", cond, reasonUnpinnedChartDeployed)
	}
}

// Pausing the HelmOp makes Fleet regenerate the Bundle with the pin, but the
// paused BundleDeployments keep the unpinned deployment: the component stays
// held, and nothing is nudged.
func TestVerifyBundleVersions_PausedComponentStaysHeld(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(bvcPinned), paused: true,
		bds: []bvcBD{{version: "", applied: true}}})
	if wait := f.verify(t); wait != 0 {
		t.Fatalf("wait = %v, want no requeue while held", wait)
	}
	if got := f.resync(t, bvcLocal); got != "" {
		t.Fatalf("resync annotation = %q, want none", got)
	}
	if cond := f.condition(); cond == nil || cond.Reason != reasonUnpinnedChartDeployed {
		t.Fatalf("condition = %+v, want %s", cond, reasonUnpinnedChartDeployed)
	}
}

// Once the BundleDeployments carry the pin again, a paused HelmOp is no
// longer held, so the next render unpauses it.
func TestVerifyBundleVersions_PausedComponentWithThePinIsReleased(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(bvcPinned), paused: true,
		bds: []bvcBD{{version: bvcPinned, applied: true}}})
	f.verify(t)
	if cond := f.condition(); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Fatalf("condition = %+v, want False", cond)
	}
	held, err := f.r.holdHelmOp(context.Background(), f.w, bvcLocal, bvcName)
	if err != nil || held {
		t.Fatalf("holdHelmOp = %v, %v; want false, nil", held, err)
	}
}

// With several clusters, the latest unpinned deployment decides: a Retry
// made before it does not approve its downgrade.
func TestVerifyBundleVersions_LatestUnpinnedDeploymentDecides(t *testing.T) {
	f := newBVCFixture(t, bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(""), fsg: 1, bundleFSG: 1, epoch: 1,
		bds: []bvcBD{{version: "", applied: true}, {version: "", applied: true, fsg: 1}}})
	f.verify(t)
	if cond := f.condition(); cond == nil || cond.Reason != reasonUnpinnedChartDeployed {
		t.Fatalf("condition = %+v, want %s", cond, reasonUnpinnedChartDeployed)
	}
}

// The check returns the held components, with a message for their component
// cells naming the pinned version and the Retry.
func TestVerifyBundleVersions_ReturnsHeldComponents(t *testing.T) {
	f := newBVCFixture(t,
		bvcHelmOp{ns: bvcLocal, statusVersion: bvcPinned, bundleVersion: strPtr(bvcPinned), paused: true, bds: []bvcBD{{version: "", applied: true}}},
		bvcHelmOp{ns: bvcDefault, statusVersion: bvcPinned, bundleVersion: strPtr(bvcPinned)},
	)
	_, held, err := f.r.verifyBundleVersions(context.Background(), f.w, f.keys)
	if err != nil {
		t.Fatalf("verifyBundleVersions: %v", err)
	}
	msg, ok := held[bvcLocal+"/"+bvcName]
	if len(held) != 1 || !ok {
		t.Fatalf("held = %v, want only %s/%s", held, bvcLocal, bvcName)
	}
	for _, want := range []string{strconv.Quote(bvcPinned), "Retry"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("held message %q must contain %q", msg, want)
		}
	}
}

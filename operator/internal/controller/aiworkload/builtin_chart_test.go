package aiworkload

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	stderrors "errors"
	"io"
	"strings"
	"testing"
	"time"

	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
	"github.com/SUSE/aif-operator/internal/builtinchart"
	infrahelm "github.com/SUSE/aif-operator/internal/infra/helm"
	"github.com/SUSE/aif-operator/internal/naming"
)

// reconcileBuiltin reconciles a Blueprint whose only component is the built-in
// aif-overlay chart with an inline overlay. No ClusterRepo exists, and any chart
// download fails the test: a built-in chart must come from the operator.
func reconcileBuiltin(t *testing.T, version string, edit func(*aiplatformv1alpha1.BlueprintComponent, *aiplatformv1alpha1.AIWorkload)) (*aiplatformv1alpha1.AIWorkload, client.Client, error) {
	t.Helper()
	scheme := clusterRepoErrorScheme(t)

	w := newBlueprintWorkload(time.Now())
	w.Spec.Source.Blueprint = &aiplatformv1alpha1.BlueprintSource{Name: "bi", Version: "1.0.0"}
	bp := &aiplatformv1alpha1.Blueprint{ObjectMeta: metav1.ObjectMeta{Name: naming.BlueprintCRName("bi", "1.0.0")}}
	bp.Spec.Components = []aiplatformv1alpha1.BlueprintComponent{{
		ChartRepo: builtinchart.Repo, ChartName: builtinchart.Overlay, ChartVersion: version,
		TargetNamespace: "setup", ReleaseName: "setup",
		Kustomize: inlineOverlay("overlay", "resources:\n  - ns.yaml\n"),
	}}
	if edit != nil {
		edit(&bp.Spec.Components[0], w)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w, bp).Build()
	r := &AIWorkloadReconciler{
		Client: c, Scheme: scheme, OperatorNamespace: "aif-operator",
		ChartPuller: func(context.Context, infrahelm.ChartArchiveRequest) ([]byte, error) {
			t.Fatal("a built-in chart must not be downloaded")
			return nil, nil
		},
	}
	_, _, err := r.reconcileBlueprintStatus(context.Background(), w)
	return w, c, err
}

func TestBuiltinChart_RendersEmbeddedBundleWithoutAClusterRepo(t *testing.T) {
	w, c, err := reconcileBuiltin(t, "1.0.0", nil)
	if err != nil {
		t.Fatalf("reconcileBlueprintStatus: %v", err)
	}
	name := blueprintBundleName(w.Name, builtinchart.Overlay)
	if _, ok := fleetObject(t, c, "HelmOp", name); ok {
		t.Fatal("a built-in chart has no repository a HelmOp could pull from")
	}
	b, ok := fleetObject(t, c, "Bundle", name)
	if !ok {
		t.Fatalf("embedded Bundle %s not found", name)
	}
	spec := b.Object["spec"].(map[string]any)
	res := helmOpResources(t, spec)
	if got := decodeBundleFile(t, res["aif-overlay/Chart.yaml"]); !strings.Contains(got, "name: aif-overlay") {
		t.Fatalf("Chart.yaml = %q, want the built-in chart's", got)
	}
	if _, ok := res["overlay/kustomization.yaml"]; !ok {
		t.Fatalf("resources = %v, want the component's overlay", res)
	}
	for path := range res {
		if strings.HasPrefix(path, "aif-overlay/") && path != "aif-overlay/Chart.yaml" {
			t.Fatalf("the built-in chart must hold only Chart.yaml, found %s", path)
		}
	}
	if dir, _, _ := unstructured.NestedString(spec, "kustomize", "dir"); dir != "overlay" {
		t.Fatalf("spec.kustomize.dir = %q, want overlay", dir)
	}
	if rel, _, _ := unstructured.NestedString(spec, "helm", "releaseName"); rel != "setup" {
		t.Fatalf("helm.releaseName = %q, want setup", rel)
	}
	if b.GetLabels()[renderDigestLabel] == "" {
		t.Fatal("embedded Bundle must carry the render-digest label")
	}
}

func TestBuiltinChart_FingerprintIsStableAcrossReconciles(t *testing.T) {
	fingerprint := func() string {
		w, c, err := reconcileBuiltin(t, "1.0.0", nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := fleetObject(t, c, "Bundle", blueprintBundleName(w.Name, builtinchart.Overlay))
		return b.GetAnnotations()[chartFingerprintAnnotation]
	}
	if a, b := fingerprint(), fingerprint(); a == "" || a != b {
		t.Fatalf("fingerprint must be non-empty and reproducible, got %q and %q", a, b)
	}
}

func TestBuiltinChart_UnknownVersionIsAnError(t *testing.T) {
	w, c, err := reconcileBuiltin(t, "9.9.9", nil)
	if err == nil {
		t.Fatal("an unknown built-in version must fail the reconcile")
	}
	if !strings.Contains(err.Error(), `no version "9.9.9"`) {
		t.Fatalf("error = %v, want the built-in version message", err)
	}
	if _, ok := fleetObject(t, c, "Bundle", blueprintBundleName(w.Name, builtinchart.Overlay)); ok {
		t.Fatal("nothing must be rendered for an unknown built-in version")
	}
}

// decodeBundleFile reads a chart file as the Bundle stores it: gzip, then base64.
func decodeBundleFile(t *testing.T, content string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(content)
	if err != nil {
		t.Fatalf("base64: %v", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	out, err := io.ReadAll(gz)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(out)
}

func TestBuiltinChart_RejectsValuesTheChartWouldIgnore(t *testing.T) {
	cases := map[string]func(*aiplatformv1alpha1.BlueprintComponent, *aiplatformv1alpha1.AIWorkload){
		"blueprint values": func(c *aiplatformv1alpha1.BlueprintComponent, _ *aiplatformv1alpha1.AIWorkload) {
			c.Values = &apixv1.JSON{Raw: []byte(`{"replicaCount":2}`)}
		},
		"blueprint valuesFrom": func(c *aiplatformv1alpha1.BlueprintComponent, _ *aiplatformv1alpha1.AIWorkload) {
			c.ValuesFrom = []aiplatformv1alpha1.ComponentValuesFrom{{SecretKeyRef: &aiplatformv1alpha1.ValuesFromKeyRef{Name: "s", Key: "values.yaml"}}}
		},
		"install-time values": func(_ *aiplatformv1alpha1.BlueprintComponent, w *aiplatformv1alpha1.AIWorkload) {
			w.Spec.ComponentValues = []aiplatformv1alpha1.ComponentValueOverride{{
				ComponentName: builtinchart.Overlay, Values: &apixv1.JSON{Raw: []byte(`{"replicaCount":2}`)},
			}}
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			w, c, err := reconcileBuiltin(t, "1.0.0", edit)
			if err == nil || !strings.Contains(err.Error(), "would be ignored") {
				t.Fatalf("error = %v, want the ignored-values message", err)
			}
			if _, ok := fleetObject(t, c, "Bundle", blueprintBundleName(w.Name, builtinchart.Overlay)); ok {
				t.Fatal("nothing must be rendered for a built-in component with values")
			}
		})
	}
}

func TestBuiltinChart_EmptyInstallValuesAreFine(t *testing.T) {
	_, _, err := reconcileBuiltin(t, "1.0.0", func(_ *aiplatformv1alpha1.BlueprintComponent, w *aiplatformv1alpha1.AIWorkload) {
		w.Spec.ComponentValues = []aiplatformv1alpha1.ComponentValueOverride{{
			ComponentName: builtinchart.Overlay, Values: &apixv1.JSON{Raw: []byte(`{}`)},
		}}
	})
	if err != nil {
		t.Fatalf("an empty values override must be accepted: %v", err)
	}
}

func TestChartTooLarge_BuiltinChartIsToldToShrinkItsOverlay(t *testing.T) {
	builtin := aiplatformv1alpha1.BlueprintComponent{ChartRepo: builtinchart.Repo, ChartName: builtinchart.Overlay}
	err := chartTooLarge(builtin, true, "the chart plus its Kustomize overlay exceed the 1 MiB Fleet bundle payload limit", "")
	if !stderrors.Is(err, errChartTooLarge) {
		t.Fatalf("error = %v, want errChartTooLarge", err)
	}
	if !strings.Contains(err.Error(), "shrink its Kustomize overlay") || strings.Contains(err.Error(), "remove the overlay") {
		t.Fatalf("message = %q, want advice to shrink the overlay, not to remove it", err)
	}

	other := aiplatformv1alpha1.BlueprintComponent{ChartRepo: "application-collection", ChartName: "comp"}
	if msg := chartTooLarge(other, true, "d", "").Error(); !strings.Contains(msg, "remove the overlay") {
		t.Fatalf("an overlay on an ordinary chart keeps its advice, got %q", msg)
	}
}

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
)

func handlerWithWorkload(t *testing.T, w *aiplatformv1alpha1.AIWorkload) (http.Handler, client.Client) {
	t.Helper()
	s := kruntime.NewScheme()
	_ = aiplatformv1alpha1.AddToScheme(s)
	c := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&aiplatformv1alpha1.AIWorkload{}).WithObjects(w).Build()
	mux := newTestMux(NewAIWorkloadHandler(c))
	return mux, c
}

func TestConfiguredUpgradeValues(t *testing.T) {
	for _, tc := range []struct {
		name, overrides string
		status          int
	}{
		{"configured", `[{"componentName":"ollama","values":{"replicas":3}}]`, http.StatusAccepted},
		{"clear", `[]`, http.StatusAccepted},
		{"unknown component", `[{"componentName":"removed","values":{}}]`, http.StatusUnprocessableEntity},
		{"all disabled", `[{"componentName":"ollama","enabled":false}]`, http.StatusUnprocessableEntity},
		{"missing target", `[]`, http.StatusUnprocessableEntity},
		{"below minimum safe version", `[]`, http.StatusBadRequest},
		{"advanced override without permission", `[{"componentName":"ollama","kustomize":{"dir":"overlay","files":{"overlay/kustomization.yaml":"resources: []"}}}]`, http.StatusForbidden},
		{"locked answer", `[{"componentName":"ollama","values":{"global":{"domain":"other.example.com"}}}]`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workload := blueprintWL("configured")
			workload.Spec.ComponentValues = []aiplatformv1alpha1.ComponentValueOverride{{
				ComponentName: "ollama", Values: &apixv1.JSON{Raw: []byte(`{"replicas":2}`)},
			}}
			if tc.name == "below minimum safe version" {
				workload.Status.MinimumSafeVersion = "rag@3.0.0"
			}
			if tc.name == "locked answer" {
				workload.Status.ResolvedValues = []aiplatformv1alpha1.ResolvedValue{{
					ComponentName: "ollama", Path: "global.domain", Value: "original.example.com", Source: "auto",
				}}
			}
			h, c := handlerWithWorkload(t, workload)
			target := &aiplatformv1alpha1.Blueprint{
				ObjectMeta: metav1.ObjectMeta{Name: "rag-2-0-0"},
				Spec: aiplatformv1alpha1.BlueprintSpec{
					DisplayName: "rag", Version: "2.0.0",
					Components: []aiplatformv1alpha1.BlueprintComponent{{ChartRepo: "repo", ChartName: "ollama", ChartVersion: "1.0.0"}},
				},
			}
			if tc.name == "locked answer" {
				target.Spec.Components[0].Values = &apixv1.JSON{Raw: []byte(`{"global":{"domain":"aif:auto-domain:ollama"}}`)}
			}
			if tc.name != "missing target" {
				if err := c.Create(context.Background(), target); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "advanced override without permission" {
				asked := 0
				h, c = advancedMux(t, advancedDecision(t, false, nil, &asked), workload, target)
			}
			body := `{"targetVersion":"2.0.0","componentValues":` + tc.overrides + `}`
			req := httptest.NewRequest("POST", "/api/v1/namespaces/default/aiworkloads/configured/upgrade", strings.NewReader(body))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("want %d, got %d: %s", tc.status, rec.Code, rec.Body.String())
			}
			var got aiplatformv1alpha1.AIWorkload
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(workload), &got); err != nil {
				t.Fatal(err)
			}
			if got.Spec.Source.Blueprint.Version != "1.0.0" {
				t.Fatal("API changed the controller-owned version")
			}
			if tc.status != http.StatusAccepted {
				if len(got.Annotations) != 0 || string(got.Spec.ComponentValues[0].Values.Raw) != `{"replicas":2}` {
					t.Fatal("rejected request changed the workload")
				}
			} else {
				if !strings.HasSuffix(got.Annotations[upgradeRequestAnnotation], "|2.0.0") {
					t.Fatal("values committed without upgrade trigger")
				}
				if tc.name == "clear" && len(got.Spec.ComponentValues) != 0 {
					t.Fatal("empty overrides did not clear previous values")
				}
				if tc.name == "configured" && string(got.Spec.ComponentValues[0].Values.Raw) != `{"replicas":3}` {
					t.Fatalf("new values not persisted: %+v", got.Spec.ComponentValues)
				}
			}
		})
	}
}

func TestConfiguredUpgradeConflictsWithConcurrentEdit(t *testing.T) {
	workload := blueprintWL("configured")
	workload.Spec.ComponentValues = []aiplatformv1alpha1.ComponentValueOverride{{
		ComponentName: "ollama", Values: &apixv1.JSON{Raw: []byte(`{"replicas":2}`)},
	}}
	target := &aiplatformv1alpha1.Blueprint{
		ObjectMeta: metav1.ObjectMeta{Name: "rag-2-0-0"},
		Spec: aiplatformv1alpha1.BlueprintSpec{
			DisplayName: "rag", Version: "2.0.0",
			Components: []aiplatformv1alpha1.BlueprintComponent{{ChartRepo: "repo", ChartName: "ollama", ChartVersion: "1.0.0"}},
		},
	}
	h, c := newAIWorkloadHandlerWithInterceptor(t, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			var concurrent aiplatformv1alpha1.AIWorkload
			if err := c.Get(ctx, client.ObjectKeyFromObject(workload), &concurrent); err != nil {
				return err
			}
			concurrent.Spec.DisplayName = "concurrent edit"
			if err := c.Update(ctx, &concurrent); err != nil {
				return err
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}, workload, target)
	body := `{"targetVersion":"2.0.0","componentValues":[{"componentName":"ollama","values":{"replicas":3}}]}`
	req := httptest.NewRequest("POST", "/api/v1/namespaces/default/aiworkloads/configured/upgrade", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d: %s", rec.Code, rec.Body.String())
	}
	var got aiplatformv1alpha1.AIWorkload
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(workload), &got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.DisplayName != "concurrent edit" {
		t.Fatal("concurrent edit was lost")
	}
	if len(got.Spec.ComponentValues) != 1 || string(got.Spec.ComponentValues[0].Values.Raw) != `{"replicas":2}` {
		t.Fatal("conflicting request committed component values")
	}
	if got.Annotations[upgradeRequestAnnotation] != "" || got.Spec.Source.Blueprint.Version != "1.0.0" {
		t.Fatal("conflicting request initiated an upgrade")
	}
}

func TestConfiguredUpgradeMapsInvalidWriteTo422(t *testing.T) {
	workload := blueprintWL("configured")
	target := &aiplatformv1alpha1.Blueprint{
		ObjectMeta: metav1.ObjectMeta{Name: "rag-2-0-0"},
		Spec: aiplatformv1alpha1.BlueprintSpec{
			DisplayName: "rag", Version: "2.0.0",
			Components: []aiplatformv1alpha1.BlueprintComponent{{ChartRepo: "repo", ChartName: "ollama", ChartVersion: "1.0.0"}},
		},
	}
	h, _ := newAIWorkloadHandlerWithInterceptor(t, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			return apierrors.NewInvalid(schema.GroupKind{Group: "ai-factory.suse.com", Kind: "AIWorkload"}, obj.GetName(), field.ErrorList{
				field.Invalid(field.NewPath("spec", "componentValues"), nil, "rejected"),
			})
		},
	}, workload, target)
	body := `{"targetVersion":"2.0.0","componentValues":[{"componentName":"ollama","values":{"replicas":3}}]}`
	req := httptest.NewRequest("POST", "/api/v1/namespaces/default/aiworkloads/configured/upgrade", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d: %s", rec.Code, rec.Body.String())
	}
}

func blueprintWL(name string) *aiplatformv1alpha1.AIWorkload {
	return &aiplatformv1alpha1.AIWorkload{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: aiplatformv1alpha1.AIWorkloadSpec{
			DisplayName: name, TargetNamespace: "ai",
			DeployStrategy: aiplatformv1alpha1.AIWorkloadDeployFleetBundle, TargetClusters: []string{"local"},
			Source: aiplatformv1alpha1.AIWorkloadSource{
				SourceType: aiplatformv1alpha1.AIWorkloadSourceBlueprint,
				Blueprint:  &aiplatformv1alpha1.BlueprintSource{Name: "rag", Version: "1.0.0"},
			},
		},
	}
}

func TestUpgradeEndpointSetsRequestAnnotation(t *testing.T) {
	h, c := handlerWithWorkload(t, blueprintWL("up"))
	body, _ := json.Marshal(map[string]string{"targetVersion": "2.0.0"})
	req := httptest.NewRequest("POST", "/api/v1/namespaces/default/aiworkloads/up/upgrade", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %s", rec.Code, rec.Body.String())
	}
	got := &aiplatformv1alpha1.AIWorkload{}
	_ = c.Get(context.TODO(), client.ObjectKey{Namespace: "default", Name: "up"}, got)
	v := got.Annotations[upgradeRequestAnnotation]
	if !strings.HasSuffix(v, "|2.0.0") || v == "|2.0.0" {
		t.Fatalf("annotation should be <nonce>|2.0.0, got %q", v)
	}
	// Spec version must be UNTOUCHED by the endpoint (controller owns the change).
	if got.Spec.Source.Blueprint.Version != "1.0.0" {
		t.Fatalf("endpoint must not mutate spec version, got %s", got.Spec.Source.Blueprint.Version)
	}
}

func TestUpgradeEndpointRejectsMissingTarget(t *testing.T) {
	h, _ := handlerWithWorkload(t, blueprintWL("up2"))
	req := httptest.NewRequest("POST", "/api/v1/namespaces/default/aiworkloads/up2/upgrade", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rec.Code)
	}
}

func appWL(name string) *aiplatformv1alpha1.AIWorkload {
	return &aiplatformv1alpha1.AIWorkload{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: aiplatformv1alpha1.AIWorkloadSpec{
			DisplayName: name, TargetNamespace: "ai",
			DeployStrategy: aiplatformv1alpha1.AIWorkloadDeployFleetBundle, TargetClusters: []string{"local"},
			Source: aiplatformv1alpha1.AIWorkloadSource{
				SourceType: aiplatformv1alpha1.AIWorkloadSourceApp,
				App:        &aiplatformv1alpha1.AppSource{ChartName: "some-chart"},
			},
		},
	}
}

// TestRecoveryEndpointsRejectAppSource guards the fix that rejects recovery operations on
// App-sourced workloads at the edge (they would otherwise sit InProgress until timeout).
func TestRecoveryEndpointsRejectAppSource(t *testing.T) {
	cases := []struct {
		path string
		body string
	}{
		{"/api/v1/namespaces/default/aiworkloads/appwl/upgrade", `{"targetVersion":"2.0.0"}`},
		{"/api/v1/namespaces/default/aiworkloads/appwl/rollback", ``},
		{"/api/v1/namespaces/default/aiworkloads/appwl/retry", ``},
	}
	for _, tc := range cases {
		h, _ := handlerWithWorkload(t, appWL("appwl"))
		req := httptest.NewRequest("POST", tc.path, bytes.NewReader([]byte(tc.body)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: want 400 for App source, got %d: %s", tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestUpgradeEndpoint404(t *testing.T) {
	h, _ := handlerWithWorkload(t, blueprintWL("exists"))
	req := httptest.NewRequest("POST", "/api/v1/namespaces/default/aiworkloads/missing/upgrade", bytes.NewReader([]byte(`{"targetVersion":"2.0.0"}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rec.Code)
	}
}

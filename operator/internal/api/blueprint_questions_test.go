package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestBlueprintQuestionsAPI(t *testing.T) {
	h := newBlueprintHandler(t)
	body := `{"spec":{"displayName":"Questions","version":"1.0.0","components":[{"chartRepo":"repo","chartName":"app","chartVersion":"1.0.0","questions":{"questions":[{"variable":"replicas","type":"int","default":2,"subquestions":[{"variable":"nested.path","custom":{"keep":[1,false]}}]}],"rancher_min_version":"2.10.0"}}]}}`
	req := httptest.NewRequest("POST", "/api/v1/blueprints", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created aiplatformv1alpha1.Blueprint
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	value := created.Spec.Components[0].Questions.Questions[0]["default"]
	value.Raw = []byte(`3`)
	created.Spec.Components[0].Questions.Questions[0]["default"] = value
	spec, err := json.Marshal(map[string]any{"spec": created.Spec})
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("PUT", "/api/v1/blueprints/"+created.Name, strings.NewReader(string(spec)))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	for _, path := range []string{"/api/v1/blueprints/" + created.Name, "/api/v1/blueprints"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"default":3`) || !strings.Contains(rec.Body.String(), `"rancher_min_version":"2.10.0"`) {
			t.Fatalf("questions lost on %s: %s", path, rec.Body.String())
		}
	}
}

func TestBlueprintQuestionsAdmission(t *testing.T) {
	c := startOwnershipEnv(t)
	ctx := context.Background()
	raw := `{"apiVersion":"ai-factory.suse.com/v1alpha1","kind":"Blueprint","metadata":{"name":"questions-admission"},"spec":{"displayName":"Questions","version":"1.0.0","components":[{"chartRepo":"repo","chartName":"app","chartVersion":"1.0.0","questions":{"questions":[{"variable":"enabled","default":false,"subquestions":[{"variable":"replicas","default":2,"options":{"arbitrary":[1,true]}}]}],"rancher_min_version":"2.10.0"}}]}}`
	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	want, _, err := unstructured.NestedMap(obj.Object, "spec")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, obj); err != nil {
		t.Fatal(err)
	}
	var got aiplatformv1alpha1.Blueprint
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &got); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(got.Spec.Components[0].Questions)
	if err != nil {
		t.Fatal(err)
	}
	var questions map[string]any
	if err := json.Unmarshal(data, &questions); err != nil {
		t.Fatal(err)
	}
	expected := want["components"].([]any)[0].(map[string]any)["questions"]
	expectedJSON, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	var expectedDocument map[string]any
	if err := json.Unmarshal(expectedJSON, &expectedDocument); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(expectedDocument, questions) {
		t.Fatalf("admission pruned questions: %s", data)
	}
	for i, invalid := range []any{map[string]any{}, map[string]any{"questions": "not-an-array"}, map[string]any{"questions": []any{"not-an-object"}}} {
		bad := obj.DeepCopy()
		bad.SetResourceVersion("")
		bad.SetUID("")
		bad.SetName([]string{"missing-questions", "invalid-array", "invalid-item"}[i])
		components, _, err := unstructured.NestedSlice(bad.Object, "spec", "components")
		if err != nil {
			t.Fatal(err)
		}
		components[0].(map[string]any)["questions"] = invalid
		if err := unstructured.SetNestedSlice(bad.Object, components, "spec", "components"); err != nil {
			t.Fatal(err)
		}
		if err := c.Create(ctx, bad); !apierrors.IsInvalid(err) {
			t.Fatalf("expected admission failure, got %v", err)
		}
	}
}

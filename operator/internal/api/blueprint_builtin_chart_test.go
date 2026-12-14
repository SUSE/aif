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

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func builtinChartBody(chartName, chartVersion string, extra map[string]any) string {
	component := map[string]any{"chartRepo": "aif-builtin", "chartName": chartName, "chartVersion": chartVersion, "targetNamespace": "acme"}
	for k, v := range extra {
		component[k] = v
	}
	spec := map[string]any{"displayName": "Acme", "version": "1.0.0", "components": []any{component}}
	b, _ := json.Marshal(map[string]any{"spec": spec})
	return string(b)
}

func TestBlueprint_ValidatesBuiltinChart(t *testing.T) {
	cases := []struct{ name, chart, version, wantErr string }{
		{"unknown chart", "nope", "1.0.0", `has no chart "nope"`},
		{"unknown version", "aif-overlay", "9.9.9", `has no version "9.9.9"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range blueprintWriteMethods {
				w, _ := serveBlueprintWrite(t, method, builtinChartBody(tc.chart, tc.version, nil), interceptor.Funcs{})
				var apiErr APIError
				_ = json.Unmarshal(w.Body.Bytes(), &apiErr)
				if w.Code != http.StatusUnprocessableEntity || apiErr.Code != ErrCodeInvalidInput || !strings.Contains(apiErr.Message, tc.wantErr) {
					t.Fatalf("%s: want 422 containing %q, got %d: %s", method, tc.wantErr, w.Code, w.Body.String())
				}
			}
		})
	}
}

func TestBlueprint_AcceptsBuiltinChart(t *testing.T) {
	for _, method := range blueprintWriteMethods {
		w, _ := serveBlueprintWrite(t, method, builtinChartBody("aif-overlay", "1.0.0", nil), interceptor.Funcs{})
		if w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("%s: want success, got %d: %s", method, w.Code, w.Body.String())
		}
	}
}

func TestBlueprint_RejectsValuesForBuiltinChart(t *testing.T) {
	cases := map[string]map[string]any{
		"values":     {"values": map[string]any{"replicaCount": 2}},
		"valuesFrom": {"valuesFrom": []any{map[string]any{"secretKeyRef": map[string]any{"name": "s", "key": "values.yaml"}}}},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			for _, method := range blueprintWriteMethods {
				w, _ := serveBlueprintWrite(t, method, builtinChartBody("aif-overlay", "1.0.0", extra), interceptor.Funcs{})
				var apiErr APIError
				_ = json.Unmarshal(w.Body.Bytes(), &apiErr)
				if w.Code != http.StatusUnprocessableEntity || apiErr.Code != ErrCodeInvalidInput || !strings.Contains(apiErr.Message, "would be ignored") {
					t.Fatalf("%s: want 422 about ignored %s, got %d: %s", method, name, w.Code, w.Body.String())
				}
			}
		})
	}
}

func TestBlueprint_AcceptsEmptyValuesForBuiltinChart(t *testing.T) {
	for _, extra := range []map[string]any{{"values": map[string]any{}}, {"values": nil}} {
		for _, method := range blueprintWriteMethods {
			w, _ := serveBlueprintWrite(t, method, builtinChartBody("aif-overlay", "1.0.0", extra), interceptor.Funcs{})
			if w.Code != http.StatusCreated && w.Code != http.StatusOK {
				t.Fatalf("%s: want success for %v, got %d: %s", method, extra, w.Code, w.Body.String())
			}
		}
	}
}

func TestBlueprint_RejectsQuestionsForBuiltinChart(t *testing.T) {
	question := map[string]any{"variable": "replicaCount", "type": "int"}
	shared := func(q map[string]any) map[string]any {
		return map[string]any{"questions": []any{q}}
	}
	cases := map[string]string{
		"embedded": builtinChartBody("aif-overlay", "1.0.0", map[string]any{"questions": map[string]any{"questions": []any{question}}}),
		"shared": withSharedQuestions(builtinChartBody("aif-overlay", "1.0.0", nil),
			shared(map[string]any{"component": "aif-overlay", "variable": "replicaCount"})),
		"shared subquestion": withSharedQuestions(builtinChartBody("aif-overlay", "1.0.0", nil),
			shared(map[string]any{"component": "other", "variable": "enabled", "subquestions": []any{
				map[string]any{"component": "aif-overlay", "variable": "replicaCount"},
			}})),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			for _, method := range blueprintWriteMethods {
				w, _ := serveBlueprintWrite(t, method, body, interceptor.Funcs{})
				var apiErr APIError
				_ = json.Unmarshal(w.Body.Bytes(), &apiErr)
				if w.Code != http.StatusUnprocessableEntity || apiErr.Code != ErrCodeInvalidInput || !strings.Contains(apiErr.Message, "questions would be ignored") {
					t.Fatalf("%s: want 422 about ignored questions, got %d: %s", method, w.Code, w.Body.String())
				}
			}
		})
	}
}

func withSharedQuestions(body string, questions map[string]any) string {
	var doc map[string]any
	_ = json.Unmarshal([]byte(body), &doc)
	doc["spec"].(map[string]any)["questions"] = questions
	b, _ := json.Marshal(doc)
	return string(b)
}

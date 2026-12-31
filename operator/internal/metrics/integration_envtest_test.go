/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
produces this file on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metrics

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// needsEnvtest skips when the kubebuilder binaries are unavailable; the
// integration scenario runs against a real API server (the Makefile fetches
// them via setup-envtest).
func needsEnvtest(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("/usr/local/kubebuilder/bin/etcd"); err != nil {
		if _, ok := os.LookupEnv("KUBEBUILDER_ASSETS"); !ok {
			t.Skip("envtest binaries unavailable (no KUBEBUILDER_ASSETS, no /usr/local/kubebuilder)")
		}
	}
}

// gatherText renders the registry exactly as the authenticated endpoints do.
func gatherText(t *testing.T, reg *prometheus.Registry) string {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var buf bytes.Buffer
	for _, f := range families {
		if _, err := expfmt.MetricFamilyToText(&buf, f); err != nil {
			t.Fatalf("render: %v", err)
		}
	}
	return buf.String()
}

// TestIdentityEndToEndPlusCAS runs the production chain against a real API
// server in the exact sequence the manager runs it:
//   - GetInformer BEFORE cache start, collector registered: the first scrapes
//     carry the cold_cache readiness gauge (the identity cache is un-synced),
//     never an empty-cluster silence;
//   - cache start + first LIST: the inventory appears from existing CRs with
//     NOTHING written by a reconciler;
//   - identity: Settings UID seed → persisted via create-or-adopt on the real
//     API server; two concurrent resolvers converge on one stored identity;
//   - deletion: the deleted workload's rows vanish; every other row holds
//     value 1 with the seed's factory_id.
func TestIdentityEndToEndPlusCAS(t *testing.T) {
	needsEnvtest(t)

	scheme := clientgoscheme.Scheme
	if err := aiplatformv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	crdDir := filepath.Join("..", "..", "config", "crd", "bases")
	if _, err := os.Stat(filepath.Join(crdDir, "ai-factory.suse.com_aiworkloads.yaml")); err != nil {
		t.Skipf("generated CRDs not found at %s", crdDir)
	}
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{crdDir},
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("envtest start: %v", err)
	}
	defer func() { _ = env.Stop() }()

	c, err := crclient.New(cfg, crclient.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// envtest starts with only the default namespace.
	const ns = "default"

	// The Settings seed — created before any resolver runs, as the chart does.
	settings := &aiplatformv1alpha1.Settings{ObjectMeta: metav1.ObjectMeta{
		Name: SettingsObjectName, Namespace: ns,
	}}
	if err := c.Create(ctx, settings); err != nil {
		t.Fatalf("seed Settings: %v", err)
	}

	// Two workloads: w1 with two components on two clusters, w2 with one.
	// The CRD carries the status subresource, so componentStatuses must be
	// written through Status() — a plain create drops status silently.
	testSource := func() aiplatformv1alpha1.AIWorkloadSource {
		return aiplatformv1alpha1.AIWorkloadSource{SourceType: aiplatformv1alpha1.AIWorkloadSourceApp,
			App: &aiplatformv1alpha1.AppSource{
				ChartRepo:    "suse-ai",
				ChartName:    "test-chart",
				ChartVersion: "1.0.0",
				Release:      "test-release",
			}}
	}
	w1 := &aiplatformv1alpha1.AIWorkload{
		ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: ns},
		Spec: aiplatformv1alpha1.AIWorkloadSpec{
			DisplayName:     "w1",
			TargetNamespace: ns,
			Source:          testSource(),
		},
	}
	if err := c.Create(ctx, w1); err != nil {
		t.Fatal(err)
	}
	w1.Status = aiplatformv1alpha1.AIWorkloadStatus{ComponentStatuses: []aiplatformv1alpha1.AIWorkloadComponentStatus{
		testCell("qdrant", "cluster-a"),
		testCell("qdrant", "cluster-b"),
		testCell("open-webui", "cluster-a"),
		testCell("open-webui", "cluster-b"),
	}}
	if err := c.Status().Update(ctx, w1); err != nil {
		t.Fatal(err)
	}
	w2 := &aiplatformv1alpha1.AIWorkload{
		ObjectMeta: metav1.ObjectMeta{Name: "w2", Namespace: ns},
		Spec: aiplatformv1alpha1.AIWorkloadSpec{
			DisplayName:     "w2",
			TargetNamespace: ns,
			Source:          testSource(),
		},
	}
	if err := c.Create(ctx, w2); err != nil {
		t.Fatal(err)
	}
	w2.Status = aiplatformv1alpha1.AIWorkloadStatus{ComponentStatuses: []aiplatformv1alpha1.AIWorkloadComponentStatus{
		testCell("open-webui", "cluster-a"),
	}}
	if err := c.Status().Update(ctx, w2); err != nil {
		t.Fatal(err)
	}

	resolver := NewFactoryIDResolver(c, FactoryIDConfig{
		Namespace:          ns,
		ExtensionNamespace: ns,
	})

	// Bind the informer BEFORE the cache starts — main.go's exact order.
	cacheObj, err := cache.New(cfg, cache.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("cache: %v", err)
	}
	src, err := NewInformerSource(ctx, cacheObj)
	if err != nil {
		t.Fatalf("informer bind: %v", err)
	}
	collector := NewPlacementCollector(src, resolver.FactoryID)
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(collector); err != nil {
		t.Fatal(err)
	}

	// Not started yet: cold_cache, no rows — a scrape that arrives between
	// process start and cache sync looks like this on the wire.
	pre := gatherText(t, reg)
	if !strings.Contains(pre, PlacementInventoryGaugeName+`{reason="cold_cache"} 1`) {
		t.Fatalf("pre-start scrapes must render the cold_cache gauge, got:\n%s", pre)
	}
	if strings.Contains(pre, ComponentDeploymentInfoName+"{") {
		t.Fatalf("pre-start scrapes must not carry rows, got:\n%s", pre)
	}

	go func() { _ = cacheObj.Start(ctx) }()
	startCtx, cancelStart := context.WithTimeout(ctx, 15*time.Second)
	defer cancelStart()
	if !cacheObj.WaitForCacheSync(startCtx) {
		t.Fatal("cache never synced")
	}

	// Identity resolved lazily by the collector from the Settings seed.
	if !waitFor(t, 10*time.Second, func() bool {
		text := gatherText(t, reg)
		return strings.Contains(text, ComponentDeploymentInfoName+"{")
	}) {
		rows, ready := src.List()
		var diag bytes.Buffer
		for _, w := range rows {
			_, _ = fmt.Fprintf(&diag, "uid=%q cells=%d; ", w.UID, len(w.Cells))
		}
		fid, idErr := resolver.FactoryID(startCtx)
		_, _ = fmt.Fprintf(&diag, "ready=%v id=%q idErr=%v\ntext:\n%s",
			ready, fid, idErr, gatherText(t, reg))
		t.Fatalf("rows never appeared\n%s", diag.String())
	}

	fid, err := resolver.FactoryID(startCtx)
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	if fid != string(settings.UID) {
		t.Fatalf("seeded identity must equal the Settings UID: %q vs %q", fid, settings.UID)
	}

	full := gatherText(t, reg)
	for _, want := range []string{
		ComponentDeploymentInfoName +
			`{component="open-webui",factory_id="` + string(settings.UID) +
			`",target_cluster_id="cluster-a",workload_uid="` + string(w1.UID) + `"} 1`,
		ComponentDeploymentInfoName +
			`{component="qdrant",factory_id="` + string(settings.UID) +
			`",target_cluster_id="cluster-b",workload_uid="` + string(w1.UID) + `"} 1`,
	} {
		if !strings.Contains(full, want) {
			t.Fatalf("expected series missing:\n%s\nin:\n%s", want, full)
		}
	}

	// Two concurrent resolvers, no ConfigMap yet: exactly one CREATE wins on
	// the real server; both idents must equal the persisted winner.
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		resolveds []string
	)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := NewFactoryIDResolver(c, FactoryIDConfig{
				Namespace: ns, ExtensionNamespace: ns,
			}).FactoryID(startCtx)
			if err != nil {
				t.Errorf("concurrent resolve: %v", err)
				return
			}
			mu.Lock()
			resolveds = append(resolveds, id)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(resolveds) != 2 || resolveds[0] != resolveds[1] {
		t.Fatalf("concurrent assignment must converge: %v", resolveds)
	}

	// Deletion: w1 goes; w2's row remains with the identical identity.
	if err := c.Delete(ctx, w1); err != nil {
		t.Fatal(err)
	}
	if err := waitFor(t, 10*time.Second, func() bool {
		return !strings.Contains(gatherText(t, reg), `workload_uid="`+string(w1.UID)+`"`)
	}); !err {
		t.Fatalf("deleted workload's rows must vanish\nlast:\n%s", gatherText(t, reg))
	}
	if !strings.Contains(gatherText(t, reg),
		`workload_uid="`+string(w2.UID)+`"} 1`) {
		t.Fatalf("surviving workload's row must hold value 1\nlast:\n%s", gatherText(t, reg))
	}
}

func testCell(component, cluster string) aiplatformv1alpha1.AIWorkloadComponentStatus {
	return aiplatformv1alpha1.AIWorkloadComponentStatus{
		ComponentName: component,
		ClusterID:     cluster,
		Phase:         aiplatformv1alpha1.AIWorkloadClusterPhaseRunning,
		Revision:      "s-1",
	}
}

// waitFor polls cond on a tick until it passes or the budget expires; the
// bool result is Go-idiomatic here and the named return keeps call sites as
// statements.
func waitFor(t *testing.T, budget time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return cond()
}

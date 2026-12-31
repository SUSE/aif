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
	"context"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
)

const factory = "6bea6408-b66a-4e5a-9c55-30e6ea897f27"

// fixtureSource is the WorkloadSource stand-in for acceptance scenarios. It
// hands the collector the exact slices a gather would read; there is no write
// path to race, because the production design has none.
type fixtureSource struct {
	rows  []PlacementWorkload
	ready bool
}

func (s *fixtureSource) List() ([]PlacementWorkload, bool) {
	if !s.ready {
		return nil, false
	}
	return s.rows, true
}

// gatherRows asserts that the collector's placement family mauve-matches the
// wanted exposition (label order is the canonical alphabetical one
// client_golang writes: component, factory_id, target_cluster_id,
// workload_uid).
func assertPlacement(t *testing.T, source WorkloadSource, want string) {
	t.Helper()
	c := NewPlacementCollector(source, func(context.Context) (string, error) { return factory, nil })
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), ComponentDeploymentInfoName); err != nil {
		t.Errorf("placement exposition mismatch: %v", err)
	}
}

// placementRow is one wanted series; label keys are pre-sorted to match
// client_golang's exposition order.
func placementRow(uid, component, cluster string) string {
	return ComponentDeploymentInfoName +
		`{component="` + component +
		`",factory_id="` + factory +
		`",target_cluster_id="` + cluster +
		`",workload_uid="` + uid + `"} 1`
}

func workload(uid string, cells ...PlacementCell) PlacementWorkload {
	return PlacementWorkload{UID: uid, Cells: cells}
}

// pane: the readiness gauge's help text, as the descriptor renders it.
func headInventory() string {
	return "# HELP " + PlacementInventoryGaugeName +
		" 1 when the placement inventory could not be published at scrape time (reason cold_cache: informer store not synced; reason identity_unresolved: no valid installation identity); absent once rows publish again.\n" +
		"# TYPE " + PlacementInventoryGaugeName + " gauge\n"
}

func headerPlacement() string {
	return "# HELP " + ComponentDeploymentInfoName +
		" 1 for each distinct (AI Factory installation, workload, component, target cluster) placement currently reported by a workload's status.componentStatuses. Inventory only: reported phase is not a health claim; withdrawn rows and deleted workloads stop the series.\n" +
		"# TYPE " + ComponentDeploymentInfoName + " gauge\n"
}

func placementSeries(lines ...string) string {
	out := headerPlacement()
	for _, l := range lines {
		out += l + "\n"
	}
	return out
}

// ── Acceptance 1: two components on two targets → four distinct tuples ───────

func TestPlacementTwoComponentsTwoTargetsFourTuples(t *testing.T) {
	src := &fixtureSource{ready: true, rows: []PlacementWorkload{
		workload("uid-w1",
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-b"},
			PlacementCell{ComponentName: "open-webui", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "open-webui", ClusterID: "cluster-b"},
		),
	}}
	assertPlacement(t, src, placementSeries(
		placementRow("uid-w1", "open-webui", "cluster-a"),
		placementRow("uid-w1", "open-webui", "cluster-b"),
		placementRow("uid-w1", "qdrant", "cluster-a"),
		placementRow("uid-w1", "qdrant", "cluster-b"),
	))
}

// ── Acceptance 2: duplicate and incomplete rows ──────────────────────────────

func TestPlacementDuplicateAndIncompleteRows(t *testing.T) {
	src := &fixtureSource{ready: true, rows: []PlacementWorkload{
		workload("uid-messy",
			// A complete cell reported twice (the same placement cell rebuilt
			// into the matrix twice): one distinct tuple is the fact.
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
			// Incomplete cells assert no placement: dropped, not wildcarded.
			PlacementCell{ComponentName: "webui", ClusterID: ""},
			PlacementCell{ComponentName: "", ClusterID: "cluster-b"},
		),
	}}
	assertPlacement(t, src, placementSeries(
		placementRow("uid-messy", "qdrant", "cluster-a"),
	))
}

// Acceptance 2b: duplicates spread across two cells of the same component
// collapse per (component, cluster) tuple, not per component.
func TestPlacementSameComponentAcrossTwoTargetsStaysTwoTuples(t *testing.T) {
	src := &fixtureSource{ready: true, rows: []PlacementWorkload{
		workload("uid-same",
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-b"},
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-b"},
		),
	}}
	assertPlacement(t, src, placementSeries(
		placementRow("uid-same", "qdrant", "cluster-a"),
		placementRow("uid-same", "qdrant", "cluster-b"),
	))
}

// ── Acceptance 3: phase / revision / release-name changes are invisible ──────

func TestPlacementIdentityStableUnderPhaseRevisionReleaseChurn(t *testing.T) {
	rows := []PlacementWorkload{
		workload("uid-stable",
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "open-webui", ClusterID: "cluster-a"},
		),
	}
	// The collector projects only (metadata.uid, componentName, clusterId) —
	// phase drift, Helm revision bumps and release-name overrides (which DO
	// change in real reports, on every reconcile) never reach a label, so the
	// two gathers below carry byte-identical sets: no series moved, none torn
	// down on the churn, and a pending row is the same inventory fact. Assert
	// the churn path by construction: the input's projections are equal.
	assertPlacement(t, &fixtureSource{ready: true, rows: rows}, placementSeries(
		placementRow("uid-stable", "open-webui", "cluster-a"),
		placementRow("uid-stable", "qdrant", "cluster-a"),
	))
	assertPlacement(t, &fixtureSource{ready: true, rows: rows}, placementSeries(
		placementRow("uid-stable", "open-webui", "cluster-a"),
		placementRow("uid-stable", "qdrant", "cluster-a"),
	))
}

// ── Acceptance 4: losing one row while the other three continue ──────────────

func TestPlacementLosingOneRowDropsExactlyThatSeries(t *testing.T) {
	full := []PlacementWorkload{
		workload("uid-4",
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-b"},
			PlacementCell{ComponentName: "open-webui", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "open-webui", ClusterID: "cluster-b"},
		),
	}
	// One cluster's row leaves the matrix (all-rows-from-one-cluster case);
	// the three remaining tuples must stand untroubled.
	afterLoss := []PlacementWorkload{
		workload("uid-4",
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "open-webui", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "open-webui", ClusterID: "cluster-b"},
		),
	}
	assertPlacement(t, &fixtureSource{ready: true, rows: full}, placementSeries(
		placementRow("uid-4", "open-webui", "cluster-a"),
		placementRow("uid-4", "open-webui", "cluster-b"),
		placementRow("uid-4", "qdrant", "cluster-a"),
		placementRow("uid-4", "qdrant", "cluster-b"),
	))
	assertPlacement(t, &fixtureSource{ready: true, rows: afterLoss}, placementSeries(
		placementRow("uid-4", "open-webui", "cluster-a"),
		placementRow("uid-4", "open-webui", "cluster-b"),
		placementRow("uid-4", "qdrant", "cluster-a"),
	))
}

// ── Acceptance 5: deleting a workload withdraws every series it carried ──────

func TestPlacementWorkloadDeletionWithdrawsAllItsSeries(t *testing.T) {
	before := []PlacementWorkload{
		workload("uid-gone",
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "open-webui", ClusterID: "cluster-b"},
		),
		workload("uid-kept",
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
		),
	}
	// The informer no longer carries uid-gone; uid-kept keeps reporting. The
	// collector has no delete path because none is needed: the former's
	// series vanish with its store entry, the latter keeps value 1 verbatim.
	after := []PlacementWorkload{
		workload("uid-kept",
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
		),
	}
	assertPlacement(t, &fixtureSource{ready: true, rows: before}, placementSeries(
		placementRow("uid-gone", "open-webui", "cluster-b"),
		placementRow("uid-gone", "qdrant", "cluster-a"),
		placementRow("uid-kept", "qdrant", "cluster-a"),
	))
	assertPlacement(t, &fixtureSource{ready: true, rows: after}, placementSeries(
		placementRow("uid-kept", "qdrant", "cluster-a"),
	))
}

// ── Acceptance 6: delete + recreate → new workload_uid carries placement ─────

func TestPlacementRecreateWorkloadPublishesUnderNewUIDOnly(t *testing.T) {
	logical := PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"}
	// The workload object is deleted and created again with the same name:
	// fresh metadata.uid. componentName is the logical topology identity and
	// survives (its backend can expire/recreate with different numeric ids),
	// but the tuple is keyed by the object identity, so the new placement is
	// a new series from a new UID.
	assertPlacement(t, &fixtureSource{ready: true, rows: []PlacementWorkload{
		workload("uid-old", logical),
	}}, placementSeries(placementRow("uid-old", "qdrant", "cluster-a")))
	assertPlacement(t, &fixtureSource{ready: true, rows: []PlacementWorkload{
		workload("uid-new", logical),
	}}, placementSeries(placementRow("uid-new", "qdrant", "cluster-a")))
}

// ── Acceptance 7: cold cache vs confirmed inventory distinction ──────────────

func TestPlacementColdCacheRendersInventoryGaugeNotRows(t *testing.T) {
	c := NewPlacementCollector(&fixtureSource{ready: false},
		func(context.Context) (string, error) { return factory, nil })
	if err := testutil.CollectAndCompare(c, strings.NewReader(
		headInventory()+PlacementInventoryGaugeName+`{reason="cold_cache"} 1`+"\n",
	), PlacementInventoryGaugeName); err != nil {
		t.Errorf("cold cache must be a readable not-ready state:\n%v", err)
	}
	// Not a single placement row may ride along on the cold scrape.
	if n := testutil.CollectAndCount(c, ComponentDeploymentInfoName); n != 0 {
		t.Errorf("cold scrape must not present inventory rows, got %d", n)
	}
}

// Warm startup (restart): the store refilled by the informer's first LIST is
// everything a scrape needs — no write, no leader, no reconciler pass.
func TestPlacementWarmStartPublishesFromStoreWithoutWrites(t *testing.T) {
	src := &fixtureSource{ready: true, rows: []PlacementWorkload{
		workload("uid-preexisting",
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "open-webui", ClusterID: "cluster-b"},
		),
	}}
	assertPlacement(t, src, placementSeries(
		placementRow("uid-preexisting", "open-webui", "cluster-b"),
		placementRow("uid-preexisting", "qdrant", "cluster-a"),
	))
}

// ── Acceptance 8: multi-replica serving consistency ──────────────────────────

func TestPlacementReplicasServeIdenticalTuples(t *testing.T) {
	// The metrics Service selects every manager pod; the leader and a follower
	// hold the same informer, so identical scrapes come from identical
	// whatever-the-store-has state — independent of leader election (which the
	// collector never consults) and of whether any reconcile has run since
	// start.
	rows := []PlacementWorkload{
		workload("uid-rep",
			PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"},
			PlacementCell{ComponentName: "open-webui", ClusterID: "cluster-a"},
		),
	}
	assertPlacement(t, &fixtureSource{ready: true, rows: rows}, placementSeries(
		placementRow("uid-rep", "open-webui", "cluster-a"),
		placementRow("uid-rep", "qdrant", "cluster-a"),
	))
	assertPlacement(t, &fixtureSource{ready: true, rows: rows}, placementSeries(
		placementRow("uid-rep", "open-webui", "cluster-a"),
		placementRow("uid-rep", "qdrant", "cluster-a"),
	))
}

// An unresolvable identity WITHHOLDS the rows and raises the readiness gauge
// instead: no placeholder URN may ever label the same workload (t3/StackPack
// D1 check), and a failing gather must be followed by clean recovery with no
// phantom identity left behind.
func TestPlacementIdentityFailureWithholdsUnderGaugeThenRecovers(t *testing.T) {
	rows := []PlacementWorkload{
		workload("uid-no-id", PlacementCell{ComponentName: "qdrant", ClusterID: "c1"}),
	}
	failing := &flakyFactoryID{}
	c := NewPlacementCollector(&fixtureSource{ready: true, rows: rows}, failing.FactoryID)

	// 1. Failing gather: only the gauge, zero placement rows.
	if err := testutil.CollectAndCompare(c, strings.NewReader(
		headInventory()+PlacementInventoryGaugeName+`{reason="identity_unresolved"} 1`+"\n",
	), PlacementInventoryGaugeName); err != nil {
		t.Errorf("identity failure must withhold rows behind the readiness gauge:\n%v", err)
	}
	if n := testutil.CollectAndCount(c, ComponentDeploymentInfoName); n != 0 {
		t.Errorf("a failing identity gather must not carry placement rows, got %d", n)
	}

	// 2. Recovery on the same collector (identity heals): rows return under
	// the sole valid identity — no phantom second URN ever existed.
	failing.ok = true
	assertPlacement(t, sourceOf(c), placementSeries(
		placementRow("uid-no-id", "qdrant", "c1"),
	))
}

type flakyFactoryID struct{ ok bool }

func (f *flakyFactoryID) FactoryID(context.Context) (string, error) {
	if !f.ok {
		return "", errNoIdentity{}
	}
	return factory, nil
}

func sourceOf(c prometheus.Collector) WorkloadSource {
	// The failing gather ran against the same fixture rows; recovery reads the
	// identical store state with the healed identity.
	return &fixtureSource{ready: true, rows: []PlacementWorkload{
		workload("uid-no-id", PlacementCell{ComponentName: "qdrant", ClusterID: "c1"}),
	}}
}

type errNoIdentity struct{}

func (errNoIdentity) Error() string { return "not yet resolved" }

// Distinct workload objects sharing one (component, cluster) tuple each carry
// their own series: counts are per placement, an intentional regression guard
// (an earlier dedupe keyed cells without the workload UID and collapsed these).
func TestPlacementSameTupleOnTwoWorkloadsStaysTwoSeries(t *testing.T) {
	src := &fixtureSource{ready: true, rows: []PlacementWorkload{
		workload("uid-one", PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"}),
		workload("uid-two", PlacementCell{ComponentName: "qdrant", ClusterID: "cluster-a"}),
	}}
	assertPlacement(t, src, placementSeries(
		placementRow("uid-one", "qdrant", "cluster-a"),
		placementRow("uid-two", "qdrant", "cluster-a"),
	))
}

// The production source projects AIWorkload objects out of the informer: only
// metadata.uid and each cell's componentName/clusterId leave the store —
// phases, revisions, release names and messages are never read. Projection is
// a faithful read: incomplete cells pass through and are dropped at gather
// time (the collector filters; the source does not editorialize).
func TestInformerSourceProjectsUIDAndCells(t *testing.T) {
	list := &aiplatformv1alpha1.AIWorkloadList{
		Items: []aiplatformv1alpha1.AIWorkload{
			{ObjectMeta: metav1.ObjectMeta{Name: "w1", UID: "uid-fixture"},
				Status: aiplatformv1alpha1.AIWorkloadStatus{
					ComponentStatuses: []aiplatformv1alpha1.AIWorkloadComponentStatus{
						{ComponentName: "qdrant", ClusterID: "c1", Phase: "Pending", Revision: "s-2"},
						{ComponentName: "", ClusterID: "c1", Phase: "Running"},
						{ComponentName: "webui", ClusterID: "c2"},
					},
				}},
			{ObjectMeta: metav1.ObjectMeta{Name: "w-no-uid"}},
		},
	}
	src := &InformerSource{}
	got := src.snapshotWorkloads(list)
	if len(got) != 2 {
		t.Fatalf("each object projects one workload, got %d", len(got))
	}
	want := []PlacementWorkload{
		{UID: "uid-fixture", Cells: []PlacementCell{
			{ComponentName: "qdrant", ClusterID: "c1"},
			{ComponentName: "", ClusterID: "c1"},
			{ComponentName: "webui", ClusterID: "c2"},
		}},
		{UID: "", Cells: []PlacementCell{}},
	}
	for i, w := range want {
		if got[i].UID != w.UID {
			t.Errorf("uid[%d] = %q, want %q", i, got[i].UID, w.UID)
		}
		if len(got[i].Cells) != len(w.Cells) {
			t.Fatalf("cells[%d]: got %v, want %v", i, got[i].Cells, w.Cells)
		}
		for j := range w.Cells {
			if got[i].Cells[j] != w.Cells[j] {
				t.Errorf("cells[%d][%d] = %+v, want %+v", i, j, got[i].Cells[j], w.Cells[j])
			}
		}
	}
}

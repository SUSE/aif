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
// Package metrics exposes the AI Factory operator's own Prometheus metrics
// beyond controller-runtime's built-ins. The placement inventory is served by
// the manager's authenticated HTTPS metrics server (:8443) and carries no
// downstream resource joins or health policies — those belong to later work.
package metrics

import (
	"context"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
	crcache "sigs.k8s.io/controller-runtime/pkg/cache"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// Names of the placement instrumentation.
const (
	ComponentDeploymentInfoName = "aif_component_deployment_info"
	// PlacementInventoryGaugeName is the inventory readiness signal: 1 while
	// a scrape cannot publish the current inventory facts and rows must be
	// withheld. Two reasons exist today:
	//   cold_cache          — the informer store has not synced yet (process
	//                          start, restart re-list): the inventory is
	//                          UNKNOWN, never "empty";
	//   identity_unresolved — the installation identity could not be resolved
	//                          to a valid UUID this scrape.
	// Consumers must key absence of rows on this gauge's closure, never on
	// the row count: an empty cluster and a scraping-too-early must look
	// different on the wire.
	PlacementInventoryGaugeName = "aif_placement_inventory_gauge"
	coldCacheReason             = "cold_cache"
	identityUnresolvedReason    = "identity_unresolved"
)

// Label names of aif_component_deployment_info.
const (
	// FactoryIDLabel identifies the AI Factory installation the workload
	// belongs to, so independent installations are never summed.
	FactoryIDLabel = "factory_id"
	// WorkloadUIDLabel is the AIWorkload's metadata.uid: stable across phase
	// drift, Helm revisions and release-name changes, and distinct from the
	// workload's name when a delete+recreate rebuilds it.
	WorkloadUIDLabel = "workload_uid"
	// ComponentLabel is the component's logical name as reported in the
	// status cell. It is the stable topology identity: a component can be
	// expired and recreated behind it with a changed backend numeric ID, and
	// the tuple — and therefore the time series — still holds.
	ComponentLabel = "component"
	// TargetClusterIDLabel is the target cluster the component row reports.
	TargetClusterIDLabel = "target_cluster_id"
)

// There is deliberately NO placeholder/unknown factory_id fallback: a
// placeholder would mint a second URN for the same workload while the real
// identity is resolving (a downstream join would see the placement under both
// identities, and rekey when the real one heals). Identity failure therefore
// WITHHOLDS the rows behind the inventory gauge instead of relabeling them.

// validFactoryID reports whether the resolved identity is a UUID-shaped
// string. The collector enforces it independently of the resolver: whatever
// produced an identity (chart flag, persisted ConfigMap, API field), a
// non-UUID never reaches the gauge labels.
func validFactoryID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// PlacementCell is one (component, cluster) element of a reported
// status.componentStatuses cell, reduced to the identity the metric labels.
type PlacementCell struct {
	ComponentName string
	ClusterID     string
}

// valid reports whether the cell carries both halves of its identity. A cell
// missing either cannot assert a truthful placement and is dropped by the
// gather rather than published under an empty label.
func validCell(c PlacementCell) bool {
	return c.ComponentName != "" && c.ClusterID != ""
}

// placementKey deduplicates within one gather: the metric counts distinct
// (workload, component, cluster) tuples, so a repeated cell inside one
// workload's matrix is one fact, while the same (component, cluster) tuple
// reported by another workload object is a separate placement.
type placementKey struct {
	uid  string
	cell PlacementCell
}

// PlacementWorkload is the slice of a workload fact the inventory counts: the
// workload's metadata.uid and the reported cells.
type PlacementWorkload struct {
	UID   string
	Cells []PlacementCell
}

// WorkloadSource hands the collector the placement facts for a scrape. The
// second return is readiness: false means the underlying store has not synced
// (process start, restart re-list) and the inventory is UNKNOWN — callers and
// downstream dashboards must not read it as an empty cluster.
type WorkloadSource interface {
	List() ([]PlacementWorkload, bool)
}

// placementCollector serves the placement inventory as a read-only view.
//
// Why a collector, not a GaugeVec the reconcilers Set: publishing into
// client_golang takes several calls (delete-then-set per workload, or
// Reset-then-Set wholesale), and a scrape landing between them reads a
// strip-mined registry — a coordinated Gather against the pinned
// client_golang observed 4 → 0 → 3 rows across exactly such a window. Building
// the metric family during Collect from one locked informer-store List leaves
// no intermediate state on the wire: each scrape receives one internally
// consistent snapshot, whatever the reconcilers are mid-doing.
//
// The same shape answers multi-replica serving. The chart's metrics Service
// selects every manager pod and none is guaranteed to be the leader (during a
// rolling upgrade there may be none yet): a GaugeVec written only by the
// elected replica would present valid scrape targets whose registries are
// empty — indistinguishable from a cluster with no workloads. An informer
// exists on every replica regardless of leadership, so every pod serves the
// same current inventory.
//
// Warm restart also needs no write: the informer's initial LIST refills the
// store before any reconcile runs, so an existing CR set is republished from
// the cache alone. Withdrawal is likewise automatic — a matrix row removed,
// or the workload gone, simply stops appearing. Deletion has no special
// handling here: the object leaves the store and thereby the next gather.
type placementCollector struct {
	source WorkloadSource
	// factoryID resolves the installation identity per scrape; the resolver
	// memoizes, so steady-state cost is a mutex hit per gather.
	factoryID func(ctx context.Context) (string, error)

	componentInfo *prometheus.Desc
	inventoryRead *prometheus.Desc
}

// NewPlacementCollector builds the serving collector. factoryID may be nil
// during early wiring; a nil or failing resolver withholds the rows behind
// the inventory gauge (reason identity_unresolved) rather than ever publishing
// them under a placeholder identity.
func NewPlacementCollector(source WorkloadSource, factoryID func(ctx context.Context) (string, error)) prometheus.Collector {
	return &placementCollector{
		source:    source,
		factoryID: factoryID,
		componentInfo: prometheus.NewDesc(
			ComponentDeploymentInfoName,
			"1 for each distinct (AI Factory installation, workload, component, target cluster) placement currently reported by a workload's status.componentStatuses. Inventory only: reported phase is not a health claim; withdrawn rows and deleted workloads stop the series.",
			[]string{FactoryIDLabel, WorkloadUIDLabel, ComponentLabel, TargetClusterIDLabel},
			nil,
		),
		inventoryRead: prometheus.NewDesc(
			PlacementInventoryGaugeName,
			"1 when the placement inventory could not be published at scrape time (reason cold_cache: informer store not synced; reason identity_unresolved: no valid installation identity); absent once rows publish again.",
			[]string{"reason"},
			nil,
		),
	}
}

// Compile-time unchecked-collector contract: Describe intentionally emits
// nothing so the registry never holds a fixed set of descriptors for a family
// that is empty on some scrapes.
var _ prometheus.Collector = (*placementCollector)(nil)

func (c *placementCollector) Describe(chan<- *prometheus.Desc) {}

// Collect serves exactly one internally consistent snapshot per scrape. The
// gate: rows publish only when the store is synced AND a valid UUID identity
// resolved; otherwise the readiness gauge explains why rows are withheld this
// scrape, and nothing else goes on the wire. There is deliberately NO fallback
// label value: "unknown" would be a second URN for the same workload while
// identity resolves, rekeying when it heals.
func (c *placementCollector) Collect(ch chan<- prometheus.Metric) {
	rows, ready := c.source.List()
	if !ready {
		ch <- prometheus.MustNewConstMetric(c.inventoryRead, prometheus.GaugeValue, 1, coldCacheReason)
		return
	}

	var factoryID string
	if c.factoryID != nil {
		if id, err := c.factoryID(context.TODO()); err == nil {
			factoryID = id
		}
		// Resolution errors collapse with empty results into the same
		// withhold path below — the next scrape retries identity.
	}
	if !validFactoryID(factoryID) {
		ch <- prometheus.MustNewConstMetric(c.inventoryRead, prometheus.GaugeValue, 1, identityUnresolvedReason)
		return
	}

	seen := make(map[placementKey]struct{})
	for _, w := range rows {
		if w.UID == "" {
			// No UID, no tuple identity worth publishing: skipped rather
			// than emitted under an empty workload_uid label.
			continue
		}
		for _, cell := range w.Cells {
			if !validCell(cell) {
				// An incomplete cell (missing componentName or clusterId)
				// asserts nothing truthful; emit nothing rather than
				// inventing a wildcard label that would collide across
				// unrelated incomplete cells.
				continue
			}
			key := placementKey{uid: w.UID, cell: cell}
			if _, dup := seen[key]; dup {
				// A repeated cell is one placement reported twice within
				// one workload's matrix; the metric counts distinct
				// tuples. Two DIFFERENT workloads sharing a
				// (component, cluster) tuple do not collapse — each is
				// placed, so each carries its own series.
				continue
			}
			seen[key] = struct{}{}
			ch <- prometheus.MustNewConstMetric(
				c.componentInfo,
				prometheus.GaugeValue,
				1,
				factoryID, w.UID, cell.ComponentName, cell.ClusterID,
			)
		}
	}
}

// ── Production source: the manager's shared informer ─────────────────────────

// InformerSource reads AIWorkloads from the manager cache.
//
// The informer handle comes from cache.GetInformer: for the same object type
// it returns the very shared informer the AIWorkload controller already runs
// — no second watch, no extra API load — and exposes HasSynced for the
// readiness gate. Rows are read through the cache Reader's List, which takes
// the informer store's lock once (indexer.List) and deep-copies the items
// afterwards: one call, one atomic snapshot, no aliasing of objects a
// reconcile touch could mutate mid-scrape.
//
// Before the informer has synced — and exactly during a restart's re-list —
// List reports not-ready instead of an empty cluster, and Collect renders the
// dedicated inventory gauge for that state.
type InformerSource struct {
	reader crclient.Reader
	// synced is nil-safe: a nil informer handle reports not-ready rather than
	// panicing on a race with manager start.
	synced func() bool
}

// NewInformerSource binds the placement source to the manager cache. The
// informer gets created (not started — the manager starts it with the rest of
// the runnables) and shares the AIWorkload controller's configuration.
func NewInformerSource(ctx context.Context, cache crcache.Cache) (WorkloadSource, error) {
	informer, err := cache.GetInformer(ctx, &aiplatformv1alpha1.AIWorkload{}, crcache.BlockUntilSynced(false))
	if err != nil {
		return nil, err
	}
	return &InformerSource{
		reader: cache,
		synced: informer.HasSynced,
	}, nil
}

// snapshotWorkloads is the concrete PlacementWorkload list, extracted from one
// deep-copied List. All extraction happens on the snapshot, never on live
// store objects.
func (s *InformerSource) snapshotWorkloads(list *aiplatformv1alpha1.AIWorkloadList) []PlacementWorkload {
	out := make([]PlacementWorkload, 0, len(list.Items))
	for i := range list.Items {
		w := &list.Items[i]
		cells := make([]PlacementCell, 0, len(w.Status.ComponentStatuses))
		for j := range w.Status.ComponentStatuses {
			cells = append(cells, PlacementCell{
				ComponentName: w.Status.ComponentStatuses[j].ComponentName,
				ClusterID:     w.Status.ComponentStatuses[j].ClusterID,
			})
		}
		out = append(out, PlacementWorkload{UID: string(w.UID), Cells: cells})
	}
	return out
}

// List implements WorkloadSource.
func (s *InformerSource) List() ([]PlacementWorkload, bool) {
	if s.synced == nil || !s.synced() {
		return nil, false
	}
	var list aiplatformv1alpha1.AIWorkloadList
	// Cache read errors are transient (re-list in flight after a bookmark
	// drop, watch relist churn): unknown beats wrong, so not-ready. A real
	// misconfiguration resurfaces on every scrape and is not silent.
	if err := s.reader.List(context.TODO(), &list); err != nil {
		return nil, false
	}
	return s.snapshotWorkloads(&list), true
}

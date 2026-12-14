# Workload placement metrics

The operator exposes `aif_component_deployment_info` on its authenticated metrics endpoint. A gauge value of 1 means the operator's AIWorkload status reports the component on that target. A pending placement is included. When the operator removes the entry from status, the series disappears on the next successful scrape.

| Label | Source |
| --- | --- |
| `factory_id` | UUID persisted for this Factory installation across operator restarts and upgrades. |
| `workload_uid` | Kubernetes UID of the AIWorkload. Deleting and recreating a workload gives it a new identity. |
| `component` | Logical component name from `status.componentStatuses[].componentName`. |
| `target_cluster_id` | Rancher cluster ID from the same status entry's `clusterId`. |

For example, `count by (factory_id, target_cluster_id) (aif_component_deployment_info)` counts the reported workload components per target. Use the scrape target's `up` series to check reachability. When the endpoint can be scraped but the cache or installation identity is unavailable, the operator withholds placement rows and emits `aif_placement_inventory_gauge{reason="cold_cache"}` or `aif_placement_inventory_gauge{reason="identity_unresolved"}` with value 1. A successful scrape of a ready, empty inventory has neither signal.

To collect through a ServiceMonitor, set `metrics.serviceMonitor.enabled`, match your scraper's selector labels, and configure its credentials and trust for the metrics Service. See the [chart values](../charts/aif-operator/values.yaml) for the supported options. Workload readiness and the identity of the live downstream Kubernetes resources require additional evidence.

# Workload placement metrics

The operator exposes `aif_component_deployment_info` on its authenticated metrics endpoint. A gauge value of 1 means the operator's AIWorkload status reports the component on that target. A pending placement is included. When the operator removes the entry from status, the series disappears on the next successful scrape.

| Label | Source |
| --- | --- |
| `factory_id` | UUID persisted for this Factory installation across operator restarts and upgrades. |
| `workload_uid` | Kubernetes UID of the AIWorkload. Deleting and recreating a workload gives it a new identity. |
| `component` | Logical component name from `status.componentStatuses[].componentName`. |
| `target_cluster_id` | Rancher cluster ID from the same status entry's `clusterId`. |

## Count placements across scrapers

An operator can report the same placement through multiple scrape targets.
Collapse replicas by the four identity labels before counting per target.

```promql
count by (factory_id, target_cluster_id) (
  max by (factory_id, workload_uid, component, target_cluster_id) (
    aif_component_deployment_info
  )
)
```

Check the operator scrape target's `up` series before interpreting an empty result.
When the endpoint can be scraped but the cache or installation identity is unavailable, the operator withholds placement rows and emits `aif_placement_inventory_gauge{reason="cold_cache"}` or `aif_placement_inventory_gauge{reason="identity_unresolved"}` with value 1. A successful scrape of a ready, empty inventory has neither signal.

## Use a shared scraper on the management cluster

A deployment can have application metrics turned off and still appear in
the operator's inventory. The example assumes the scraper selects the
label shown and reads Secret references. Adjust the selector, monitor
namespace and certificate name for your installation.

```yaml
metrics:
  enable: true
  serviceMonitor:
    enabled: true
    namespace: monitoring
    labels:
      observability.suse.com/agent: scrape
    existingCredentialsSecret:
      name: operator-scrape
      key: token
    tlsConfig:
      caSecret: operator-trust
      serverName: aif-operator-metrics.factory.svc
```

Supply a bearer token authorized for the operator's `/metrics` endpoint and
the CA bundle in `tls.crt` in the monitor namespace. Keep application
credentials separate. The monitor uses HTTPS and disables redirects. For
a SUSE Observability Agent with a Target Allocator, enable mTLS between the
allocator and scraper, permit the monitor namespace and scope Secret access
there. See [Agent scraping](https://documentation.suse.com/cloudnative/suse-observability/latest/en/use/metrics/k8s-otel-prometheus-scraping.html)
and the [chart options](../charts/aif-operator/values.yaml).

After credential rotation, verify a fresh authenticated scrape before revoking
the old credential. Discovery of the monitor alone cannot establish delivery.

## Correlate the result

Use the same installation ID in any management-cluster inventory producer.
Join on the workload UID, logical component and Rancher target ID within
that Factory. A namespace, Blueprint version or Helm release name can occur
on several clusters. Confirm a Fleet release against its BundleDeployment
and resolve the target's observability cluster name before linking resources.
Use the current pod UID and a recent application scrape to check telemetry.
A running workload can have Fleet drift or a failing application scrape.
The operator series alone cannot identify either condition.

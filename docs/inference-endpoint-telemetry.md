# SUSE Inference Endpoint 1.1.0 telemetry

The [bundled Blueprint](../charts/aif-operator/files/blueprints/inference-endpoint-litellm-vllm-1.1.0.yaml)
uses `vllm-stack` 0.1.14 and LiteLLM 1.106.4, the same chart versions as
Inference Endpoint 1.0.2. With no overrides it installs no
monitors and sends no router traces. A destination can provide metrics,
router traces, both, or neither. The workload never installs a collector
or backend. The shared receiver owns the export credentials.

## Upgrading an existing workload

Back up the PostgreSQL volume `data-litellm-postgresql-0` and retain the
matching credentials before upgrading. Rollback is disabled because LiteLLM
can migrate the database schema. LiteLLM depends on `vllm-stack` and starts
after it. The router Service and model cache names carry over from 1.0.2.

For upgrades from 1.0.1, move overrides and dependency references from
`vllm` to `vllm-stack`. The renamed release creates a new model cache PVC
and downloads the weights again. Once the new router is ready, point
clients and any models saved through the LiteLLM API or UI at
`http://vllm-stack-router-service:80/v1`. The bundled model already uses
that address. Keep `vllm` as the product label on engine metrics.

## Choosing a destination in Rancher

In **Install Blueprint → Review**, use **Automatic**, **Configure** or **Off**.
Automatic checks each selected cluster through the current user's Rancher
proxy. No cluster discovery runs for other Blueprints. It looks in the
`suse-observability-agent` namespace. The platform team must control that
namespace and its Services. Automatic mode assumes a trusted route inside
the cluster. Choose Off if the network does not meet that requirement.

* **Router traces** require a unique Agent gateway Service with an
  `otlp-grpc` port and a ready endpoint. In Configure, enter an integration
  namespace and optionally an explicit Service name. A local AI Collector
  with an `otlp` port on 4317 is also accepted by name. Use **Check again**
  after edits. The wizard never accepts a remote URL or API token.
* **Metrics** require ServiceMonitor support and a single Agent release
  with ready scraper and allocator endpoints, including the allocator's
  HTTPS listener for mTLS. After verifying the prerequisites below, an
  administrator can mark approved workload namespaces on the **Target
  Allocator Service**. The optional Factory annotation
  `ai-factory.suse.com/litellm-metrics-namespaces` takes a comma-separated
  list of exact namespace names. There is no wildcard. For example, a
  value of `research,staging` enables automatic selection for those two
  namespaces only. This is a Factory convention. It grants no access.
  Without that signal, use Configure and explicitly confirm protected
  scraping after checking the prerequisites. Remove the approval when
  credentials, selectors or permissions change.
* **Off** works without discovery. The wizard can still install the
  workload if the Agent is absent or discovery is forbidden. It requests
  no Secrets. It checks Services, matching EndpointSlices and the
  monitoring API resource list. A successful check does not prove delivery
  to the backend or entitlement to an AI StackPack.

Installation creates an independent AIWorkload for each selected cluster.
Manage defaults to **Keep current settings**. For a pre-existing AIWorkload
spanning multiple clusters, edit shared values in Configuration. No single
cluster's endpoint is projected onto the others.

## Applying the annotation

Read the JSON string in `metadata.annotations["ai-factory.suse.com/telemetry"]`
from the trusted, operator-bundled `suse-inference-endpoint-1-1-0` in
`suse-default`. Treat the annotation as data. A matching name or a copied
label on a user-supplied Blueprint does not establish provenance.

1. Accept version `1` and the known `metrics` and `traces` maps. Each map
   associates a component's `chartName` with a Helm values patch. Reject unknown
   fields, components, value types or placeholders. The operator never evaluates
   the annotation itself.
2. Check each selected cluster independently. A single AIWorkload shares its
   `spec.componentValues` across targets. Apply a signal only if every target
   meets its requirements and can use the same patch. Split workloads for
   incompatible endpoints. Leave unavailable or ambiguous signals off.
3. Merge selected patches into the corresponding `{componentName, values}`
   entries. Preserve unrelated settings. Lists replace existing lists, so
   check custom callbacks and `vllm-stack.extraObjects` for conflicts first. The
   stock callback list retains `detect_prompt_injection`. Never overwrite a
   customized list silently.
4. To turn a signal off, restore the prior values at its managed paths or
   remove only the overrides that the integration added. Preserve subsequent
   manual changes. Keep the metrics patches for both components together.

## Metrics prerequisites

The `vllm-stack` chart renders both ServiceMonitors from its bundled `extraObjects`
only when `aifTelemetry.metrics` is true. Both use the release namespace,
interval `15s` and label `observability.suse.com/agent: scrape`. Neither
changes Deployment selectors. The LiteLLM chart's own monitor stays off.

| Monitor with default releases | Service selection | Named port and path |
|---|---|---|
| `vllm-stack-aif-engines` | `app.kubernetes.io/instance=vllm-stack` and `app.kubernetes.io/component=serving-engine` | `service-port` (80 to 8000), `/metrics` |
| `vllm-stack-aif-litellm` | Service `litellm`, both `app.kubernetes.io/name` and `app.kubernetes.io/instance` equal to `litellm` | `http` (4000), `/metrics/` |

Require the `monitoring.coreos.com/v1` ServiceMonitor CRD, a single scraper
that selects these monitors and a trusted application namespace. A gateway
listening on OTLP alone cannot scrape them. For SUSE Observability Agent
1.7.71, check OTel Prometheus scraping and the Target Allocator selectors.
List the application namespace in
`otel.prometheusScraping.targetAllocator.prometheusCR.secretNamespaces`.
The allocator needs a Role and RoleBinding there and mTLS for credential
delivery to scrapers. Confirm that the scraper supports ServiceMonitor
`authorization.credentials` without asking the wizard to read a Secret.

The platform owner provisions `litellm-metrics` (entry `key`) in the application
namespace and authorizes the scraper to read it. Use a credential accepted by
LiteLLM for metrics. The monitor references it as a bearer credential and
disables redirects. No credential belongs in component values or UI discovery.
Require a protected path to the HTTP endpoint. Allocator mTLS only covers
credential delivery. Never fall back to anonymous scraping. Do not enable
auto-discovery of other Services with this credential.

**Validate the pinned chart and image before automatic activation.**
The Blueprint sets the LiteLLM image to `registry.suse.com/ai/containers/litellm:v1.106.4`.
Confirm the exact Service name, labels, port, protected endpoint and simultaneous
guardrail and Prometheus callbacks. Keep metrics off if those assumptions fail.
A different release name, namespace or service layout requires a matching
monitor. A mismatch can produce no target even with a Ready workload.

The engine and router both expose port 8000. Exclude these endpoints from
existing broad discovery jobs, including the SUSE AI Collector's default
`.*vllm.*` job. Disable competing LiteLLM jobs too. Off removes the managed
monitors and Prometheus callback. It cannot suppress the engine's native
metrics endpoint or stop an independent scraper.

## Router traces and identity

Replace the entire `${OTLP_GRPC_ENDPOINT}` value with a verified local gRPC
Service address such as `gateway.observability.svc:4317`. Use a DNS name and
port only. Reject URLs, paths, credentials and unresolved placeholders. Check
ready endpoints and transport compatibility. The router defaults to plaintext
gRPC. Leave traces off unless the route is protected and the router build has
been verified to emit metadata only. Never collect prompts or responses.
There is no LiteLLM or engine tracing callback in this profile.

Scrapes keep selected numeric series, use the Service name as `job` and the
pod UID as `instance`, and label the product with `suse_ai_product`.

The LiteLLM profile exports deployment attempts and failures, input and
output tokens, and request latency. It limits application labels to
`requested_model`. Check that aliases are safe to export. Verify the
actual labels after any image change. A metric name filter alone cannot
remove client IPs, user, team or API key metadata.

Count model attempts with `litellm_deployment_total_requests_total` at
the scrape endpoint, filtered to the model. Proxy request counters can
include other routes. Compare the attempt count with `vllm:request_success_total`
for successful engine requests. Retries and fallback can change their ratio.
Check names in the destination before writing queries. The OTLP path can
normalize the first counter to `litellm_deployment_requests_total`.

For the SUSE AI extension, verify the corresponding OTLP resource attributes on the
shared pipeline. A metric label alone does not establish `suse.ai.product`.
Keep the observed Kubernetes namespace and cluster, and scope
`service.namespace` by destination when services have identical names.
Verify model attribution and service relationships separately.

## Offline checks and acceptance

Run from the repository root with Helm, helm-unittest, Python 3 and yq v4.
Use local chart directories or packages. Omitting either variable skips its
chart render. A mismatched chart version fails the corresponding check.

```sh
helm unittest charts/aif-operator
VLLM_CHART=/path/to/vllm-stack-0.1.14.tgz \
LITELLM_CHART=/path/to/litellm-1.106.4.tgz \
python3 charts/aif-operator/tests/test_inference_telemetry.py
```

Before rollout, send ten successful requests without retries to one of two
same-named deployments. Check that only its counters rise by ten across
replicas, the router is excluded from engine metrics and traces contain no
payload. Verify rejection of invalid scrape credentials. Test startup and
inference during a receiver outage, bounded buffering, recovery, and turning
both signals off. Rendering alone cannot establish ingestion or availability.

# SUSE AI Operator

Helm chart to deploy the SUSE AI Operator on Kubernetes.

The SUSE AI Operator manages the lifecycle of the AI extension in a Rancher-managed cluster using the `InstallAIExtension` custom resource.
It integrates with Rancher catalogs and UI plugins to enable declarative installation and management of the AI extension.

**Homepage:** <https://github.com/SUSE/aif/aif-operator>

## Maintainers

| Name | Email | Url |
| ---- | ------ | --- |
| SUSE LLC |  | <https://www.suse.com> |

## Prerequisites

- Kubernetes 1.24+
- Helm 3.x or 4.x. Declaring catalogs in `blueprintCatalogs` while also adding catalogs on the Settings page needs server-side apply; see [Blueprint catalogs](#blueprint-catalogs).
- Rancher 2.13 or later installed (for UIPlugin and ClusterRepo integration, and for the APIService that serves the operator API; see [API aggregation parameters](#api-aggregation-parameters))

The following CRDs must exist before adding the operator:
  - `uiplugins.catalog.cattle.io`
  - `clusterrepos.catalog.cattle.io`
  - `apiservices.management.cattle.io` (unless `aggregation.enabled=false`)
  - `gitrepos.fleet.cattle.io` (for the Git-sourced blueprint catalogs, enabled by default)

You can verify with:
```bash
kubectl get crd uiplugins.catalog.cattle.io
kubectl get crd clusterrepos.catalog.cattle.io
kubectl get crd apiservices.management.cattle.io
kubectl get crd gitrepos.fleet.cattle.io
```

Helm checks every resource the chart renders against the cluster before it runs any hook, so a missing CRD fails the install with `no matches for kind ... ensure CRDs are installed first`. The chart's pre-install hook only waits for these CRDs to become `Established`. Automation that installs Rancher and the operator together should wait for them before running `helm install` (`--for=create` needs kubectl 1.31 or later; `--for=condition` alone fails at once on a CRD that does not exist yet):
```bash
CRDS="crd/uiplugins.catalog.cattle.io crd/clusterrepos.catalog.cattle.io crd/apiservices.management.cattle.io crd/gitrepos.fleet.cattle.io"
kubectl wait --for=create --timeout=10m $CRDS
kubectl wait --for=condition=Established --timeout=5m $CRDS
```

## CRD Management

This chart ships CRDs under the standard Helm `crds/` directory and additionally
upgrades them via a `pre-install`/`pre-upgrade` hook Job using server-side apply
(field manager `aif-operator-crds`). The two paths are complementary, not
competing:

| Phase | Who writes the CRDs |
|---|---|
| `helm install` | Helm's native `crds/` path, then the hook Job re-applies and takes field ownership |
| `helm upgrade` | The hook Job only — Helm never touches `crds/` after install (Helm 3 **and** Helm 4) |
| `helm uninstall` | Nobody touches the CRDs — they (and any custom resources you keep) are left intact. See the note below on which custom resources persist |

**Why both paths are needed**
- Helm installs `crds/` *before* it builds the release manifest. This chart's own
  `Blueprint`, `Settings`, and `InstallAIExtension` resources are release objects,
  so their kinds must already be registered at that point. Without `crds/`, a
  fresh `helm install` fails with `no matches for kind "Blueprint"` before any
  pre-install hook has a chance to run.
- Helm never upgrades CRDs from `crds/` — that is unchanged in Helm 4 — so the
  hook Job carries schema changes forward on every `helm upgrade`.

**How It Works**
- The hook Job (`crds.manageWithJob`, enabled by default) server-side-applies the
  chart's CRDs before the release's resources are created. No manual step needed.
- On install the Job re-applies what Helm just created; `--force-conflicts`
  transfers field ownership to `aif-operator-crds` once. Helm does not write the
  CRDs again, so the two managers never contend on subsequent upgrades.
- The Job only applies CRDs — it never deletes them — and CRDs from `crds/` are
  not release-manifest objects, so `helm uninstall` always leaves the CRDs
  themselves intact.
- Custom *resources* follow their own policy on uninstall, not the CRDs':
  - `Settings` carries `helm.sh/resource-policy: keep`, so it survives uninstall.
  - The bundled `Blueprint` defaults are ordinary release objects and are
    removed on uninstall (set `defaultBlueprints.enabled=false` to manage them
    yourself). Any Blueprints you create outside the chart are unaffected.
  - The `InstallAIExtension` is deliberately removed on uninstall by the
    `pre-delete` cleanup hook, which deletes the CR so the operator's finalizer
    can tear the extension down before the operator itself goes away.

The hook Job's ClusterRole is least-privilege: `create`/`list` on
`customresourcedefinitions` cluster-wide (unavoidable), and `get`/`update`/`patch`
scoped via `resourceNames` to exactly this chart's four CRDs — so the hook can
never mutate unrelated CRDs. It has no `delete`.

**Restricted environments**
If the installer may not create cluster-scoped RBAC, you have two options:

1. **Pre-provision the RBAC out-of-band.** A cluster admin creates the
   ServiceAccount + ClusterRole + ClusterRoleBinding once (see
   `templates/crds/crd-apply-rbac.yaml` for the exact rules), then install with:

   ```bash
   helm install ... \
     --set crds.rbac.create=false \
     --set crds.serviceAccountName=<pre-created-sa>
   ```

   The pre-created ServiceAccount must live in the release namespace. The Job still
   applies CRDs on every install/upgrade — no manual CRD step needed.

2. **Disable the Job** with `crds.manageWithJob=false`. CRDs are still installed
   natively from `crds/` on first install, and no `kubectl` image or cluster-scoped
   hook RBAC is required. **Note:** in this mode CRD *schema upgrades* are your
   responsibility — apply them out-of-band before each `helm upgrade`:

   ```bash
   kubectl apply --server-side -f crds/
   ```

**Air-gapped clusters**
The hook Job needs the `kubectl` image (`crds.image.*`, default
`registry.suse.com/suse/kubectl`); the same image is used by the `pre-delete`
extension-cleanup Job, so it must be mirrored regardless. Mirror it and override
`crds.image.registry`, or set the chart-wide `global.imageRegistry`. Sites that
cannot mirror it can install with `crds.manageWithJob=false` (see above) — the
native `crds/` path needs no image at all. CRDs themselves ship inside the chart;
nothing is fetched at apply time.

For private chart and Blueprint Git sources, configure the `Settings` resource
after installation:

```yaml
spec:
  registryEndpoints:
    applicationCollection: oci://harbor.internal/charts/application-collection
    suseRegistry: oci://harbor.internal/charts/suse-ai
  fleet:
    repoURL: https://gitea.internal/platform/aif.git
    branch: main
    username: platform
    credSecretRef: {name: git-credentials, key: token}
    caBundleSecretRef: {name: private-ca, key: ca.crt}
```

The selected Git credential may be a password or personal access token; both
use the same Git HTTPS username/password transport expected by Fleet. If
`username` is omitted, the operator uses the credential Secret's `username`
key, then the generic value `token`; servers that validate account names need
an explicit username. The generated Fleet `GitRepo` reads Blueprint definitions
from `blueprints/` and AIF writes GitOps deployment resources under `workloads/`.
Both AIF and Fleet use the configured Git CA and HTTPS credentials. Blueprints
continue to reference stable Rancher `ClusterRepo` names; the Settings
controller points those resources at the configured public or private chart
endpoints. See
[`docs/air-gap/operator-private-sources.md`](../../docs/air-gap/operator-private-sources.md).
Node-level image mirrors, private registry trust, and disabled default registry
fallback are still required for container images.

**GitOps (Argo CD / Flux)**
CRDs are delivered by `crds/` plus a Helm hook, so they are **not** rendered as
release objects: they do not appear in `helm diff`, and Argo CD/Flux track only
the hook, not the CRD schema. Two consequences to plan for:
- Argo CD runs the hook as a PreSync job; if you see it stall, it is usually the
  known hook SA/ClusterRole teardown ordering issue — the CRDs still apply.
- To review CRD schema changes in your GitOps pipeline, manage the manifests under
  `crds/` in a **separate** Argo Application / Flux Kustomization with
  server-side apply (and pruning disabled), and install this chart with
  `crds.manageWithJob=false`.

## Installing the Chart

This chart is distributed as an OCI Helm chart. Install the chart with the release name `aif-operator`:

```bash
helm install aif-operator \
  -n aif-operator \
  --create-namespace \
  oci://ghcr.io/suse/chart/aif-operator
```

The command deploys the SUSE AI Operator using the default configuration. See the [Parameters](#parameters) section for configurable options.

### Upgrading the Chart

Don't upgrade with plain `helm upgrade --reuse-values`: it keeps the previous release's pinned `manager.image.tag`, `aiExtension.source.helm.version` and `aiExtension.extension.version`, so the new chart would run the old operator image. Use `--reset-then-reuse-values` (Helm 3.14 or later), or pass the new versions explicitly. The chart refuses to render when one of these values is older (by major.minor) than the chart's `appVersion`, or older than `2.5.0-dev.2`, the first version that serves the operator API through Rancher's APIService (so `2.5.0-dev.1` is refused too); non-semver tags such as `latest` or digests, and empty values, are not checked. In Rancher Apps & Marketplace an upgrade sends only the values that differ from the new chart's defaults; if the upgrade form shows a pinned `manager.image.tag` or `aiExtension` version from the previous release, edit it to the new version or remove it.

```bash
helm upgrade aif-operator \
  -n aif-operator \
  --reset-then-reuse-values \
  oci://ghcr.io/suse/chart/aif-operator
```

## Personal Rancher API token retirement

The operator no longer needs a personal Rancher API token for Git chart downloads
or local Helm cleanup. The UI's **Authorize / Rancher API Access** section is
removed, and `rancherCatalog` values are deprecated and ignored. Upgrade the UI
and operator together, configure repository credentials/trust, and revoke old
personal tokens after verification. Removing a Secret does not revoke its token.

See [operation without personal tokens](../../docs/tokenless-operator.md) for the
architecture, air-gap requirements, uninstall RBAC, downstream behavior, and
upgrade/rollback procedure.

## Air-gapped image configuration

The operator and UI charts accept the same image-only values file. Copy
[`../values-airgap-images.example.yaml`](../values-airgap-images.example.yaml),
replace the example registry prefix and pull Secret name, and use that file for
both combined and separate installations.

The private registry must contain these images, preserving the repository paths
shown in the charts' `helm.sh/images` annotations:

- `ghcr.io/suse/aif-operator`
- `ghcr.io/suse/aif-ui`
- `registry.suse.com/suse/kubectl`

For example, with `global.imageRegistry: registry.example.com/ai-factory`, the
operator image resolves to
`registry.example.com/ai-factory/suse/aif-operator:<tag>`. The same prefix is
used for the CRD and cleanup hook Jobs and is forwarded to the managed UI chart.
An explicit UI override under `aiExtension.source.helm.values.global` or the
legacy `aiExtension.source.helm.values.image.registry` takes precedence, so
existing installations remain compatible.

The registry prefix does **not** redirect Helm chart sources. Mirror both OCI
charts separately and set the managed UI's private chart URL explicitly:

```bash
helm upgrade --install aif-operator \
  oci://registry.example.com/ai-factory/charts/aif-operator \
  --namespace aif-operator \
  --create-namespace \
  --version <version> \
  -f charts/values-airgap-images.example.yaml \
  --set-string aiExtension.source.helm.chartURL=oci://registry.example.com/ai-factory/charts/aif-ui \
  --set-string aiExtension.source.helm.version=<version> \
  --set-string manager.allowedRegistryHosts[0]=registry.example.com
```

`global.imagePullSecrets` supplies Kubernetes image-pull credentials; it does
not authenticate the operator's Helm chart download. Configure a private chart's
`aiExtension.source.helm.auth` and `aiExtension.source.helm.tls` Secret
references separately. Those Secrets must exist in the operator namespace.
The image-pull Secret named by the shared values must exist in both the operator
namespace and `cattle-ui-plugin-system` before installation.

For separate installation, disable the managed UI and pass the same file to the
standalone UI chart:

```bash
helm upgrade --install aif-operator \
  oci://registry.example.com/ai-factory/charts/aif-operator \
  --namespace aif-operator \
  --create-namespace \
  --version <version> \
  -f charts/values-airgap-images.example.yaml \
  --set aiExtension.enabled=false

helm upgrade --install aif-ui-server \
  oci://registry.example.com/ai-factory/charts/aif-ui \
  --namespace cattle-ui-plugin-system \
  --create-namespace \
  --version <version> \
  -f charts/values-airgap-images.example.yaml \
  --set standalone=true
```

The standalone UI chart deploys the extension catalog only. Install the
extension itself from Rancher's **Extensions** page, and update it there after
each upgrade of the UI chart; see the aif-ui chart's README, "Standalone mode".

The shared override covers images rendered by these charts only. Application
images referenced by catalogs and Blueprints must be mirrored and configured as
part of the corresponding private catalog workflow.

## Uninstalling the Chart

To uninstall the operator:

```bash
helm uninstall aif-operator -n aif-operator
```

This removes all Kubernetes resources created by the chart **except CRDs**, which must be removed manually if desired.
For example:
 `kubectl delete crd installaiextensions.ai-factory.suse.com`

## Parameters

### Global parameters

| Name                      | Description                        | Value |
| ------------------------- | ---------------------------------- | ----- |
| `global.imageRegistry`    | Registry/prefix for operator, helper Job, and managed UI images | `""`  |
| `global.imagePullSecrets` | Pull Secrets for operator, helper Job, and managed UI images | `[]`  |
| `nameOverride`            | Partially override chart name      | `""`  |
| `fullnameOverride`        | Fully override resource names      | `""`  |

### Manager parameters

#### General

| Name                       | Description                       | Default              |
| -------------------------- | --------------------------------- | -------------------- |
| `manager.replicaCount`     | Number of operator replicas       | `1`                  |
| `manager.args`             | Additional command-line arguments | `["--leader-elect"]` |
| `manager.env`              | Extra environment variables       | `[]`                 |
| `manager.temporaryStorageSizeLimit` | Writable temporary storage for Git chart fetches | `1Gi` |
| `manager.imagePullSecrets` | Image pull secrets                | `[]`                 |
| `manager.podAnnotations`   | Pod annotations                   | `{}`                 |

#### Image

| Name                       | Description               | Default                 |
| -------------------------- | ------------------------- | ----------------------- |
| `manager.image.registry`   | Operator image registry   | `ghcr.io`               |
| `manager.image.repository` | Operator image repository | `suse/aif-operator` |
| `manager.image.tag`        | Operator image tag        | `""`                    |
| `manager.image.pullPolicy` | Image pull policy         | `IfNotPresent`          |

#### Pod Security Context

| Name                                             | Description               | Default          |
| ------------------------------------------------ | ------------------------- | ---------------- |
| `manager.podSecurityContext.runAsNonRoot`        | Run container as non-root | `true`           |
| `manager.podSecurityContext.seccompProfile.type` | Seccomp profile type      | `RuntimeDefault` |

#### Container Security Context

| Name                                               | Description                | Default   |
| -------------------------------------------------- | -------------------------- | --------- |
| `manager.securityContext.allowPrivilegeEscalation` | Allow privilege escalation | `false`   |
| `manager.securityContext.readOnlyRootFilesystem`   | Read-only root filesystem  | `true`    |
| `manager.securityContext.capabilities.drop`        | Linux capabilities to drop | `["ALL"]` |

#### Resources

| Name                                | Description    | Default |
| ----------------------------------- | -------------- | ------- |
| `manager.resources.requests.cpu`    | CPU request    | `10m`   |
| `manager.resources.requests.memory` | Memory request | `64Mi`  |
| `manager.resources.limits.cpu`      | CPU limit      | `500m`  |
| `manager.resources.limits.memory`   | Memory limit   | `128Mi` |

#### Probes

| Name                                          | Description           | Default    |
| --------------------------------------------- | --------------------- | ---------- |
| `manager.probes.liveness.enabled`             | Enable liveness probe | `true`     |
| `manager.probes.liveness.httpGet.path`        | Liveness probe path   | `/healthz` |
| `manager.probes.liveness.httpGet.port`        | Liveness probe port   | `8081`     |
| `manager.probes.liveness.periodSeconds`       | Probe period          | `20`       |
| `manager.probes.liveness.initialDelaySeconds` | Initial delay         | `15`       |
| `manager.probes.readiness.enabled`             | Enable readiness probe | `true`    |
| `manager.probes.readiness.httpGet.path`        | Readiness probe path   | `/readyz` |
| `manager.probes.readiness.httpGet.port`        | Readiness probe port   | `8081`    |
| `manager.probes.readiness.periodSeconds`       | Probe period           | `10`      |
| `manager.probes.readiness.initialDelaySeconds` | Initial delay          | `5`       |

#### Scheduling

| Name                   | Description        | Default |
| ---------------------- | ------------------ | ------- |
| `manager.nodeSelector` | Node selector      | `{}`    |
| `manager.tolerations`  | Pod tolerations    | `[]`    |
| `manager.affinity`     | Pod affinity rules | `{}`    |

### Metrics parameters

| Name             | Description             | Default |
| ---------------- | ----------------------- | ------- |
| `metrics.enable` | Enable metrics endpoint | `true`  |
| `metrics.port`   | Metrics HTTPS port      | `8443`  |

> When enabled, a metrics Service and RBAC rules are created to support authenticated scraping.

### API aggregation parameters

| Name                          | Description                                                                                | Default         |
| ----------------------------- | ------------------------------------------------------------------------------------------ | --------------- |
| `aggregation.enabled`         | Register the operator API with Rancher's APIService aggregation                            | `true`          |
| `aggregation.secretNamespace` | Namespace Rancher writes the connection Secret into; keep it outside the release namespace | `cattle-system` |

> When enabled, the chart creates a cluster-scoped `management.cattle.io/v3` `APIService` named `<fullname>` (`aif-operator` by default). Rancher writes the connection Secret `<fullname>-aggregation` into `aggregation.secretNamespace` (`cattle-system` by default), the operator opens a tunnel to Rancher with it, and the UI reaches the operator API at `/v1/aif-operator` with the user's Rancher session. The operator has no other API endpoint: it does not listen on a port, and there is no operator API Service. Every request is authenticated by Rancher and authorized against the caller's permissions on the AI Factory objects.
>
> The operator requires this. With `aggregation.enabled=false` the operator API is disabled and the AI Factory UI extension does not work. Installing on a cluster without Rancher Manager fails unless it is set to `false`, because the `apiservices.management.cattle.io` CRD is missing.
>
> The connection Secret holds Rancher's tunnel token. Keep it outside the release namespace: Settings credential validation can use any Secret in the release namespace. The operator reads it with its cluster-wide Secret access and gets its name and namespace from the `AGGREGATION_SECRET_NAME` and `AGGREGATION_SECRET_NAMESPACE` environment variables. Keep the release namespace admin-only for the other credential Secrets: leave it unassigned to a Rancher project, or move it to the **System** project. If the operator uses an HTTPS proxy (`HTTPS_PROXY`), add the cluster's Service CIDR (for example `10.43.0.0/16`, the RKE2 and K3s default) to `NO_PROXY`, or the tunnel goes through the proxy. The tunnel connects to the address Rancher writes into the connection Secret, which on Rancher 2.15 is the ClusterIP of the `rancher-internal` Service in `cattle-system` (`kubectl -n cattle-system get service rancher-internal`). `NO_PROXY` never matches an IP address against a domain suffix such as `.svc`, so list the CIDR or that ClusterIP.

### Advanced customization policy

| Name                                  | Description                                                                                   | Default |
| ------------------------------------- | --------------------------------------------------------------------------------------------- | ------- |
| `advancedCustomizationPolicy.enabled` | Enforce the advanced-customization permission on AIWorkload writes that bypass the operator API | `true`  |

> The operator API lets only users who may update Blueprints (`update` on `blueprints.ai-factory.suse.com`) add or change a component's Kustomize overlay or `dependsOn`, or extend a workload that carries an overlay to a new target cluster, a new namespace, or another Blueprint or source type (a Blueprint version change does not count). The chart ships a cluster-scoped `ValidatingAdmissionPolicy` and binding, both named `<fullname>-advanced-customization`, that apply the same rule to AIWorkloads created or updated directly (kubectl, GitOps). Writes by the operator's own ServiceAccount are exempt, because the API has authorized them already. The policy fails closed (`failurePolicy: Fail`). It is rendered only when the cluster serves `admissionregistration.k8s.io/v1` `ValidatingAdmissionPolicy` (Kubernetes 1.30 or later), so the installer needs permission to create `validatingadmissionpolicies` and `validatingadmissionpolicybindings`.
>
> - **Offline renders.** Helm renders the policy only when the target reports the API, so `helm template` and Argo CD (or any render without cluster discovery) silently leave it out. Pass `--api-versions admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy` to such renders. `helm install` and `helm upgrade` print a warning in the release notes when the policy is enabled but not rendered.
> - **GitOps writers.** A Fleet or other GitOps agent that creates or updates AIWorkloads carrying Kustomize overlays or `dependsOn` overrides now needs `update` on `blueprints.ai-factory.suse.com` for those changes.
> - **Pruned dependsOn names.** The policy is stricter than the API: removing `dependsOn` names that the Blueprint no longer has needs the permission, because the policy cannot read the Blueprint.
> - **Name collisions.** The policy and binding are cluster-scoped. Two releases with the same fullname in different namespaces render the same `<fullname>-advanced-customization` names and conflict; give them different `fullnameOverride` values.

### AI Extension bundling

When `aiExtension.enabled=true`, the chart creates an `InstallAIExtension` CR that the operator reconciles to install the UI extension automatically.

| Name                                           | Description                                | Default                                  |
| ---------------------------------------------- | ------------------------------------------ | ---------------------------------------- |
| `aiExtension.enabled`                          | Create InstallAIExtension CR on install    | `true`                                   |
| `aiExtension.source.kind`                      | Source type                                | `Helm`                                   |
| `aiExtension.source.helm.chartURL`             | Helm chart URL (OCI or HTTPS)              | `oci://ghcr.io/suse/chart/aif-ui`       |
| `aiExtension.source.helm.version`              | Helm chart version                         | `2.2.0-dev.2`                            |
| `aiExtension.extension.name`                   | Extension name (UIPlugin name)             | `aif-ui`                                 |
| `aiExtension.extension.version`                | Extension version                          | `2.2.0-dev.2`                            |
| `aiExtension.cleanup.image.registry`           | kubectl image registry for cleanup job     | `registry.suse.com`                      |
| `aiExtension.cleanup.image.repository`         | kubectl image repository                   | `suse/kubectl`                           |
| `aiExtension.cleanup.image.tag`                | kubectl image tag                          | `1.35`                                   |

#### Source types

**Helm** (`aiExtension.source.kind=Helm`): The operator installs a Helm chart that deploys a container serving extension assets. It then creates a ClusterRepo pointing to the in-cluster Service and installs the extension chart from that repository, the same way Rancher's Extensions page installs extensions: a Helm release named after the extension, tagged with the ClusterRepo it came from. That release creates the UIPlugin CR that Rancher loads the extension from. Because Rancher can match the release to its catalog entry, the Extensions page shows the extension's logo and description, and does not mark it Third-Party. Everything is served from inside the cluster, so this also works air-gapped.

### RBAC helper roles

| Name                 | Description                                      | Default |
| -------------------- | ------------------------------------------------ | ------- |
| `rbacHelpers.enable` | Create helper ClusterRoles (admin/editor/viewer) | `false` |

### Default blueprints

When `defaultBlueprints.enabled=true`, the chart renders the curated `Blueprint` CRs bundled under `files/blueprints/` so they appear on the Blueprints page immediately after install — no git connectivity required.

| Name                         | Description                                         | Default |
| ---------------------------- | --------------------------------------------------- | ------- |
| `defaultBlueprints.enabled`  | Create the bundled default `Blueprint` CRs on install | `true`  |

The defaults are Helm-managed: `helm upgrade` reconciles them to the chart's current set and `helm uninstall` removes them. Each rendered Blueprint carries the marker label `ai-factory.suse.com/source: bundled`. Set `defaultBlueprints.enabled=false` to manage blueprints exclusively by other means.

### Partner blueprint catalog

The chart enables the SUSE partner blueprint catalog by default. It renders a Fleet `GitRepo` (`fleet-local/aif-partner-blueprints`) that syncs partner-contributed `Blueprint` CRs and their `BlueprintCatalog` from `https://github.com/suse/partner-blueprints.git`.

| Name                            | Description                                         | Default                                          |
| ------------------------------- | --------------------------------------------------- | ------------------------------------------------ |
| `partnerBlueprints.enabled`     | Render the partner catalog `GitRepo`                | `true`                                           |
| `partnerBlueprints.git.repoURL` | Git repository the partner catalog is synced from   | `https://github.com/suse/partner-blueprints.git` |
| `partnerBlueprints.git.branch`  | Branch to sync                                      | `main`                                           |
| `partnerBlueprints.git.paths`   | Repository folders Fleet scans                      | `[partners]`                                     |

Like the git-sourced default catalog, the `GitRepo` is a chart resource rather than a `Settings` entry. `helm upgrade` changes or removes it, and `helm uninstall` removes it; Fleet then garbage-collects the synced blueprints. Because it never shares the `Settings` catalog list, upgrading the chart leaves catalogs added on the Settings page alone, with any Helm version or apply method. To disable it:

```bash
helm upgrade aif-operator oci://ghcr.io/suse/chart/aif-operator --namespace aif-operator \
  --reuse-values --set partnerBlueprints.enabled=false
```

If a catalog added on the Settings page points at the same repository, remove it after upgrading. Otherwise two Fleet `GitRepo`s sync the same blueprints and conflict.

### Blueprint catalogs

| Name                | Description                                                                  | Default |
| ------------------- | ---------------------------------------------------------------------------- | ------- |
| `blueprintCatalogs` | Your own git-sourced blueprint catalogs, each synced by one Fleet `GitRepo`  | `[]`    |

Catalogs declared here are Helm-managed. The chart lists them in the `ai-factory.suse.com/helm-managed` annotation on the `Settings` resource. The Settings page shows them read-only, and the operator API refuses to change them. Change or remove them only with `helm upgrade`:

```bash
# Remove every Helm-declared catalog, keeping your other values
helm upgrade aif-operator oci://ghcr.io/suse/chart/aif-operator --namespace aif-operator \
  --reuse-values --set-json 'blueprintCatalogs=[]'
```

Without `--reuse-values`, Helm drops every value you set earlier, not just the catalogs. Helm replaces lists rather than merging them, so list every catalog you want to keep. A Settings-page catalog with the same name but a different repository, branch or paths makes `helm upgrade` fail with a server-side apply conflict; remove or rename it first.

Keeping catalogs added on the Settings page alongside Helm-declared ones relies on server-side apply. A fresh Helm 4 install, Rancher 2.15+ Apps & Marketplace on a fresh install, and Fleet 0.16+ use it. Helm 3 and Argo CD's default client-side apply update the `Settings` resource with a JSON merge patch instead, which replaces the whole catalog list whenever the Helm-declared list changes and drops catalogs added on the Settings page. Helm 4 keeps using client-side apply when it upgrades a release first installed with Helm 3, and so does Rancher Apps, which does not pass `--server-side`. Run one upgrade with `helm upgrade --server-side=true` to switch the release to server-side apply; later upgrades keep it. With Argo CD, enable `ServerSideApply=true`. None of this applies while `blueprintCatalogs` is empty.

After `helm uninstall`, the `Settings` resource is kept (`helm.sh/resource-policy: keep`), and so is its `helm-managed` annotation, so formerly Helm-declared catalogs stay read-only. To manage them from the Settings page again, remove the annotation:

```bash
kubectl annotate settings.ai-factory.suse.com settings -n aif-operator ai-factory.suse.com/helm-managed-
```

## Bundled blueprints

The chart ships a curated set of `Blueprint` CRs as plain YAML data files. A single template (`templates/default-blueprints.yaml`) discovers every file via `.Files.Glob`, injects the `ai-factory.suse.com/source: bundled` marker label, and renders each one — all gated by `defaultBlueprints.enabled`.

SUSE Inference Endpoint 1.1.0 supports optional metrics and router traces.
See [the telemetry integration guide](../../docs/inference-endpoint-telemetry.md)
for the destination requirements, override contract and offline checks.

### Adding a blueprint

1. Create one YAML file per blueprint **version** under `charts/aif-operator/files/blueprints/`. Adding a file is the only step — no template edits are needed.

2. Each file must be a complete, single-document `Blueprint` CR. Set `metadata.name` and the two grouping labels following the operator's naming convention:

   - **slug** = `spec.displayName` lowercased, with each run of non-`[a-z0-9]` characters replaced by a single `-`, trimmed of leading/trailing `-`.
   - `metadata.name` = `<slug>-<version>` with any `+build` metadata stripped and dots replaced by hyphens (e.g. *RAG Chatbot* `1.2.0` → `rag-chatbot-1-2-0`).
   - label `ai-factory.suse.com/blueprint-name` = `<slug>`
   - label `ai-factory.suse.com/blueprint-version` = the full `spec.version` (keeps dots).

   The UI groups versions that share the `blueprint-name` label into one card with a version selector. Do **not** set the `ai-factory.suse.com/source` label — the chart injects it.

   Example (`files/blueprints/rag-chatbot-1.1.0.yaml`):

   ```yaml
   apiVersion: ai-factory.suse.com/v1alpha1
   kind: Blueprint
   metadata:
     name: rag-chatbot-1-1-0
     labels:
       ai-factory.suse.com/blueprint-name: rag-chatbot
       ai-factory.suse.com/blueprint-version: 1.1.0
   spec:
     displayName: RAG Chatbot
     version: 1.1.0
     description: Retrieval-augmented chatbot stack.
     components:
       - chartRepo: my-repo
         chartName: my-chart
         chartVersion: 1.0.0
   ```

### Blueprint setup questions

An optional `spec.questions` document presents a single **Blueprint Setup**
form between Target Cluster and per-component Configuration during Install and
Manage. Each question has a `component` (the component's `chartName`) and a
`variable` (a Helm values path within that component). For example:

```yaml
spec:
  displayName: Example stack
  version: 1.0.0
  questions:
    questions:
      - component: backend
        variable: replicaCount
        label: Backend replicas
        type: int
        default: 2
        required: true
      - component: frontend
        variable: service.type
        label: Frontend service
        type: enum
        options: [ClusterIP, LoadBalancer]
  components:
    - chartRepo: my-repo
      chartName: backend
      chartVersion: 1.0.0
    - chartRepo: my-repo
      chartName: frontend
      chartVersion: 1.0.0
```

The UI qualifies question variables as `<component>.<variable>` for Rancher's
form renderer. Conditional `show_if` references in this shared document should
use that qualified form (for example `backend.replicaCount=2`); each nested
subquestion must also name its target component. Answers become ordinary
`AIWorkload.spec.componentValues` overrides, including in Manage mode.
Configuration remains editable and reflects shared answers when revisited.
If `spec.questions` is omitted or its array is empty, the wizard has no shared
step. Invalid or unknown component targets block progression. Define the shared
document in Blueprint YAML; copy/edit/save-as-new-version preserves it, but the
Blueprint authoring wizard does not edit question definitions.

As with component questions, put essential defaults in component `values` for
headless installs; the operator does not evaluate question defaults. Answers
are stored as regular Helm values, not Secrets.

### Per-component installation questions

Blueprint authors can embed a Rancher `questions.yaml` document under
`spec.components[].questions`. This provides a focused form without changing or
repackaging an upstream Helm chart. Define questions in Git/YAML; the Blueprint
copy/edit/save-as-new-version flows preserve the document, but do not include a
question-definition editor.

For example, the following component exposes GPU and storage settings:

```yaml
chartRepo: application-collection
chartName: ollama
chartVersion: 1.55.0
values:
  ollama:
    gpu:
      enabled: false
      number: 1
  persistentVolume:
    enabled: true
    size: 30Gi
questions:
  questions:
    - variable: ollama.gpu.enabled
      label: Enable GPU acceleration
      description: Requires compatible GPUs and drivers in the target cluster.
      type: boolean
      group: Inference
    - variable: ollama.gpu.number
      label: GPU count
      type: int
      min: 1
      show_if: "ollama.gpu.enabled=true"
      group: Inference
    - variable: persistentVolume.size
      label: Model storage size
      type: string
      required: true
      group: Storage
```

The outer `questions` field attaches the document to a component; its inner
`questions` array is the normal Rancher format. Variables refer directly to that
component's Helm values, not to another component or the Blueprint spec.
Question attributes, nested subquestions, and document metadata are preserved.
Rendering and conditional behavior follow the Rancher Questions component.

| Component metadata | Installation editor |
| --- | --- |
| `questions` omitted | Chart questions, or YAML if the chart has none |
| Nonempty embedded document | Blueprint questions replace all chart questions |
| `questions: {questions: []}` | YAML only, even if the chart has questions |

Embedded forms do not require fetching chart questions. Malformed embedded
metadata is reported rather than silently replaced with chart questions.
Unavailable chart metadata produces a warning and leaves YAML editing available.

Installation and Manage use the same component values in Form and YAML views.
Values outside the focused form are preserved, and only differences from
Blueprint defaults are saved in `AIWorkload.spec.componentValues`. Existing
answers take precedence over defaults. A question's `default` fills a missing
value only; explicit `false`, `0`, empty strings, and nulls are not replaced.
Clearing an optional numeric answer saves an explicit `null`, rather than
retaining the previous number or reapplying a default.
Put deployment-essential defaults in component `values`: the operator does not
interpret questions, and headless installations must not depend on opening a UI.
Question defaults applied by the UI are included in submitted overrides.

Enabled components are validated before Review and submission, including
collapsed panels. Invalid YAML must be fixed before continuing. Required answers
are enforced for deployment, not while authoring reusable Blueprint defaults.
Rancher's conditional questions may reset a hidden question's value to its
Blueprint default or remove a dynamically introduced value; unrelated values
are unaffected. Namespace-aware inputs receive the component namespace override,
or the deployment namespace. Resource choices still use the current Rancher
store context, not a simultaneous lookup in every selected target cluster.

Upgrading a Blueprint presents the target version's component configuration
before Review. Target defaults are combined with existing user overrides;
overrides for removed components are dropped with a visible warning. Configuration
and the upgrade trigger are submitted together, so the controller handles the
version transition before rendering the new values. Cancelling writes nothing.
The upgrade API also continues to accept version-only requests. When supplied,
`componentValues: []` clears overrides; omitting it preserves existing overrides.
This does not add value migrations or rollback snapshots.

A `password` question masks its form input only. It does **not** encrypt answers
or introduce Kubernetes Secret storage. Existing AIWorkload, Helm, Fleet, and
GitOps visibility/storage rules still apply. Avoid secret defaults in Blueprint
YAML; use chart-supported Secret references where appropriate.

Install the updated CRDs and operator before publishing questions-bearing
Blueprints and enabling the updated extension. Changing only question metadata
does not change the rendered Helm/Fleet configuration or its rollout digest.

### Components that only carry resources

A component is a Helm chart, but some Blueprints need resources to exist before their charts install (a CA, a Namespace, a CRD, a preflight check) and no chart provides them. For those, use the operator's built-in chart: `chartRepo: aif-builtin`, `chartName: aif-overlay`, `chartVersion: 1.0.0`. It renders nothing, is generated inside the operator (nothing to publish, pull or mirror, no credentials needed), and the component is its Kustomize overlay:

```yaml
components:
  - chartRepo: aif-builtin
    chartName: aif-overlay
    chartVersion: 1.0.0
    targetNamespace: my-app
    releaseName: my-app-setup
    dependsOn: [cert-manager]
    kustomize:
      dir: overlay
      files:
        overlay/kustomization.yaml: |
          resources: [namespace.yaml, ca.yaml]
        # ...
```

- `aif-builtin` is reserved (a custom repository can't use the name) and is not a ClusterRepo. The chart's content is fixed per version, so a Blueprint pins what it renders. The operator API rejects a chart or version it doesn't have when a Blueprint is saved; a Blueprint applied another way (Helm, git) is checked when the component renders.
- The chart has no templates, so it takes no Helm values: the API rejects `values`, `valuesFrom` and `questions` on the component, shared questions that target it, and install-time values for it, and the component fails to render if they are present anyway.
- `chartName` is the component's key in `dependsOn`, so a Blueprint can have **one** `aif-overlay` component.
- Resources are in the component's Helm release. Annotate a Namespace or CRD that must outlive it with `helm.sh/resource-policy: keep`.
- Every embedded overlay counts against the same 1 MiB stored-size limit as any other overlay.
- Keep resources that a chart's own hooks or pods need before they run in this component, and make that chart's component `dependsOn` it. The Run:ai Blueprint (`blueprint-src/nvidia-runai`) is the worked example.

### Validating

Run both checks from the repository root before committing. They are offline (`helm` + `yq` only — no cluster needed):

```bash
# Naming convention (metadata.name + grouping labels) and name uniqueness
bash charts/aif-operator/tests/default-blueprints-convention.sh

# Renders one CR per file, toggle on/off works, source=bundled label injected
bash charts/aif-operator/tests/default-blueprints-render.sh
```

Both print `PASS` on success. The convention check enforces the rules above; the render check confirms the files render and carry the marker label when `defaultBlueprints.enabled=true` (and nothing when `false`).

Chart changes must also pass the shared air-gap image-closure check. It renders
combined and separate deployments, enumerates containers and init containers in
all workload and hook manifests, and rejects any image outside the private
registry prefix in the example values:

```bash
bash charts/tests/airgap-image-closure.sh
```

For full CRD schema conformance (required fields, the semver pattern, `components` having at least one entry with non-empty `chartRepo`/`chartName`/`chartVersion`), validate against a cluster that has the Blueprint CRD installed:

```bash
helm template t charts/aif-operator --set defaultBlueprints.enabled=true \
  | yq 'select(.kind == "Blueprint")' \
  | kubectl apply --dry-run=server -f -
```

## Troubleshooting

### Check pod status

```bash
kubectl get pods -l app.kubernetes.io/name=aif-operator -n aif-operator
```

### Check logs

```bash
kubectl logs deploy/aif-operator -n aif-operator -f
```

### Metrics endpoint not reachable

* Ensure `metrics.enable=true`
* Verify the metrics Service exists:
``` bash
kubectl get svc -n aif-operator
```
* Confirm RBAC permissions allow access to `/metrics`

### CRD not found errors

* Ensure the CRD exists:
``` bash
kubectl get crd installaiextensions.ai-factory.suse.com
```
* Re-apply CRDs manually if required

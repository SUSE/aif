<script lang="ts" setup>
import { ref, computed, watch, onMounted, onUnmounted, reactive, getCurrentInstance } from 'vue';
import { Banner } from '@components/Banner';
import LabeledSelect from '@shell/components/form/LabeledSelect';
import AppModal from '@shell/components/AppModal';
import { BadgeState } from '@components/BadgeState';
import { getCapabilities, listAIWorkloads, upgradeAIWorkload, rollbackAIWorkload, retryAIWorkload } from '../utils/operator-api';
import { listBlueprints, groupBlueprintsByFamily, findBlueprint } from '../utils/blueprint-api';
import { seedComponentValues } from '../utils/blueprint-customize';
import { sharedQuestionErrors } from '../utils/blueprint-questions';
import {
  OPERATOR_UNREACHABLE, checkOperatorConnection, getConnectionError, isOperatorUnreachable, operatorErrorMessage,
  recheckOperatorConnection,
} from '../utils/operator-config';
import { uninstallWorkload } from '../services/workload-uninstall';
import {
  phaseBadgeColor, phaseBadgeIcon, workloadStatusMessage, hasRollbackTarget, canRollback, moveBlocked,
  rollbackBelowMinimumSafe, rollbackFloor,
} from '../utils/workload-status';
import OperatorErrorBanner from '../components/OperatorErrorBanner.vue';
import AIWorkloadDetailPanel from '../components/AIWorkloadDetailPanel.vue';
import type { AIWorkload, ComponentValueOverride } from '../types/aiworkload-types';
import BlueprintCustomizeStep from './components/wizard/BlueprintCustomizeStep.vue';
import BlueprintQuestionsStep from './components/wizard/BlueprintQuestionsStep.vue';
import BlueprintInstallReviewStep from './components/wizard/BlueprintInstallReviewStep.vue';
import type { Blueprint } from '../types/blueprint-types';
import { PRODUCT } from '../config/suseai';
import ClusterChips from '../formatters/ClusterChips.vue';
import RancherLinkCell from '../components/RancherLinkCell.vue';
import { workloadRancherLinks } from '../utils/rancher-links';
import { openWideSlideIn } from '../utils/slide-in';
import { getClusters } from '../services/cluster-service';
import type { ClusterInfo } from '../types/rancher-types';
import { useT } from '../composables/useT';
import WorkloadPodStatus from '../components/WorkloadPodStatus.vue';
import { fetchWorkloadPodStatus } from '../services/workload-pods';
import type { WorkloadPodStatusMap } from '../types/workload-pods-types';

const t       = useT();
const vm      = getCurrentInstance()!.proxy as any;
const router  = vm.$router;
const route   = vm.$route;
const cluster = (route?.params?.cluster as string) || '_';

const loading       = ref(true);
const error         = ref<string | null>(null);
const operatorError = ref<string | null>(null);

const search     = ref('');
const sortBy     = ref('name-asc');
const workloads  = ref<AIWorkload[]>([]);
const blueprints = ref<Blueprint[]>([]);
const clusters   = ref<ClusterInfo[]>([]);

// Pod-level status, keyed by `${namespace}/${name}`, for workloads that aren't Running.
const podStatus = ref<WorkloadPodStatusMap>({});

function wlKey(w: AIWorkload): string {
  return `${ w.metadata.namespace }/${ w.metadata.name }`;
}

// Trigger: only workloads not fully Running, or with an operation in progress.
function needsPodStatus(w: AIWorkload): boolean {
  return w.status?.phase !== 'Running' || w.status?.activeOperation?.state === 'InProgress';
}

// Every namespace a workload deploys into: the workload targetNamespace plus any
// per-component namespace pins from the Blueprint (which override the workload one).
// Falls back to just the workload namespace when the Blueprint can't be resolved.
function workloadNamespaces(w: AIWorkload): string[] {
  const base = w.spec.targetNamespace;
  const set = new Set<string>();
  if (base) set.add(base);
  if (w.spec.source.sourceType === 'Blueprint' && w.spec.source.blueprint) {
    const bp = findBlueprint(blueprints.value, w.spec.source.blueprint.name, w.spec.source.blueprint.version);
    for (const c of bp?.spec.components || []) {
      set.add(c.targetNamespace || base);
    }
  }
  return [...set].filter(Boolean);
}

async function refreshPodStatus() {
  const targets = workloads.value.filter(needsPodStatus);
  const results = await Promise.allSettled(
    targets.map(async w => ({ key: wlKey(w), clusters: await fetchWorkloadPodStatus(vm.$store, w, workloadNamespaces(w)) })),
  );
  const next: WorkloadPodStatusMap = {};
  for (const r of results) {
    if (r.status === 'fulfilled') next[r.value.key] = r.value.clusters;
  }
  podStatus.value = next; // healthy workloads drop out automatically
}

// ── Delete modal ───────────────────────────────────────────────────────────────
const deleteModal = reactive({
  show:      false,
  name:      '',
  namespace: '',
  display:   '',
  deleting:  false,
  workload:  null as AIWorkload | null,
});

// ── Blueprint upgrade modal ────────────────────────────────────────────────────
const upgradeModal = reactive({
  show:          false,
  workload:      null as AIWorkload | null,
  selectedVersion: '',
  upgrading:     false,
  advancedEditable: false,
  step: 'configure' as 'setup' | 'configure' | 'review',
  values: [] as ComponentValueOverride[],
  valid: false,
  // The open shared form's own state (an unparseable YAML draft).
  sharedEditorValid: true,
});
const upgradeBlueprint = computed(() => upgradeModal.workload
  ? findBlueprint(blueprints.value, upgradeModal.workload.spec.source.blueprint?.name || '', upgradeModal.selectedVersion)
  : null);
const removedUpgradeComponents = computed(() => {
  const targetNames = new Set(upgradeBlueprint.value?.spec.components.map((component) => component.chartName));
  const workload = upgradeModal.workload;
  const current = workload && findBlueprint(blueprints.value, workload.spec.source.blueprint?.name || '', workload.spec.source.blueprint?.version || '');
  const previousNames = new Set([
    ...(current?.spec.components || []).map((component) => component.chartName),
    ...(workload?.spec.componentValues || []).map((override) => override.componentName),
  ]);
  return [...previousNames].filter((name) => !targetNames.has(name));
});
// The target version's shared setup questions, answered before Configuration.
const upgradeSharedQuestions = computed(() => upgradeBlueprint.value?.spec.questions?.questions?.length
  ? upgradeBlueprint.value.spec.questions
  : undefined);
// Checked from the values, since Configuration can also change the answers.
const upgradeSharedValid = computed(() => {
  const questions = upgradeSharedQuestions.value;
  if (!questions) return true;
  const components = upgradeBlueprint.value!.spec.components;
  return upgradeModal.sharedEditorValid &&
    !sharedQuestionErrors(questions, components, seedComponentValues(components, upgradeModal.values), vm.$store.getters).length;
});
watch(() => [upgradeModal.selectedVersion, upgradeModal.show], () => {
  upgradeModal.step = upgradeSharedQuestions.value ? 'setup' : 'configure';
  upgradeModal.valid = false;
  upgradeModal.sharedEditorValid = true;
  const names = new Set(upgradeBlueprint.value?.spec.components.map((component) => component.chartName));
  upgradeModal.values = (upgradeModal.workload?.spec.componentValues || []).filter((override) => names.has(override.componentName));
});

// ── Rollback confirmation modal ─────────────────────────────────────────────────
const rollbackModal = reactive({
  show:     false,
  workload: null as AIWorkload | null,
  rolling:  false,
});

const upgradeError = ref<string | null>(null);

// ── Detail slide-in panel ───────────────────────────────────────────────────────
// Rendered by the shell's SlideInPanelManager, the same way the Fleet dashboard
// opens its resource details. See utils/slide-in for why this doesn't go through
// useShell().
function openDetailPanel(w: AIWorkload) {
  const key = wlKey(w);
  // The slide-in keeps the props it was opened with, while this page swaps in
  // fresh objects on every poll. Getters let the drawer read the live workload
  // (undefined once it's gone) instead of a snapshot.
  const live = () => workloads.value.find(x => wlKey(x) === key);

  openWideSlideIn(vm.$store, AIWorkloadDetailPanel, {
    props: {
      workload:  live,
      // The requested version (spec), not status.deployedSource: the drawer's
      // Config tab describes desired state, and flags a differing deployed version.
      blueprint: () => {
        const source = live()?.spec.source;

        return source?.sourceType === 'Blueprint'
          ? findBlueprint(blueprints.value, source.blueprint?.name || '', source.blueprint?.version || '')
          : null;
      },
      clusters: () => clusters.value,
      // Listener for the drawer's footer Manage action, which closes the drawer
      // itself. Same target as the row's Manage button for each source type.
      onManage: () => {
        const current = live();

        if (!current) return;
        if (current.spec.source.sourceType === 'App') onManage(current);
        else onCustomize(current);
      },
    },
    closeOnRouteChange: ['name', 'params', 'query'],
  });
}

const upgradeVersionOptions = computed(() => {
  if (!upgradeModal.workload) return [];
  const family = upgradeModal.workload.spec.source.blueprint?.name || '';
  const families = groupBlueprintsByFamily(blueprints.value);
  const versions = families.get(family) || [];
  return versions.map(bp => bp.spec.version);
});

const upgradeVersionSelectOptions = computed(() => {
  const w = upgradeModal.workload;
  const name = w?.spec.source.blueprint?.name || '';

  return upgradeVersionOptions.value.map(v => ({
    label:    `v${ v }${ v === w?.spec.source.blueprint?.version ? ' (current)' : '' }`,
    value:    v,
    disabled: !!w && moveBlocked(w, v, (version) => findBlueprint(blueprints.value, name, version)),
  }));
});

const upgradeTargetBlocked = computed(() => upgradeVersionSelectOptions.value.some(o => o.value === upgradeModal.selectedVersion && o.disabled));

// ── Filtering ──────────────────────────────────────────────────────────────────
const PHASE_ORDER: Record<string, number> = { Running: 0, Degraded: 1, Failed: 2, Pending: 3 };

const filteredWorkloads = computed(() => {
  const q = search.value.toLowerCase();
  const list = q
    ? workloads.value.filter(w =>
        w.metadata.name.toLowerCase().includes(q) ||
        w.spec.displayName?.toLowerCase().includes(q) ||
        w.metadata.namespace.toLowerCase().includes(q) ||
        w.spec.source.sourceType.toLowerCase().includes(q),
      )
    : [...workloads.value];
  const key = sortBy.value;
  return list.sort((a, b) => {
    switch (key) {
      case 'name-desc':
        return b.metadata.name.localeCompare(a.metadata.name);
      case 'status':
        return (PHASE_ORDER[a.status?.phase || 'Pending'] ?? 4) - (PHASE_ORDER[b.status?.phase || 'Pending'] ?? 4)
          || a.metadata.name.localeCompare(b.metadata.name);
      case 'source':
        return a.spec.source.sourceType.localeCompare(b.spec.source.sourceType)
          || a.metadata.name.localeCompare(b.metadata.name);
      default:
        return a.metadata.name.localeCompare(b.metadata.name);
    }
  });
});

// ── Helpers ────────────────────────────────────────────────────────────────────
function workloadVersion(w: AIWorkload): string {
  if (w.spec.source.sourceType === 'App') return w.spec.source.app?.chartVersion || '—';
  return w.spec.source.blueprint?.version || '—';
}

function workloadSource(w: AIWorkload): string {
  if (w.spec.source.sourceType === 'App') {
    return w.spec.source.app?.chartName || '—';
  }
  return w.spec.source.blueprint?.name || '—';
}

function linksFor(w: AIWorkload) {
  return workloadRancherLinks(w, clusters.value);
}

function unhealthyComponents(w: AIWorkload) {
  return (w.status?.componentStatuses || []).filter(c => c.phase !== 'Running');
}

// ── Data loading ───────────────────────────────────────────────────────────────
async function refresh() {
  loading.value = true;
  error.value   = null;
  await checkOperatorConnection();
  operatorError.value = getConnectionError();
  if (operatorError.value) {
    loading.value = false;
    return;
  }
  try {
    const [wlResult, bpResult, clResult] = await Promise.all([
      listAIWorkloads(),
      listBlueprints().catch(() => ({ items: [] as Blueprint[] })),
      getClusters(vm.$store).catch(() => [] as ClusterInfo[]),
    ]);
    workloads.value  = wlResult.items || [];
    blueprints.value = bpResult.items || [];
    clusters.value   = clResult;
    void refreshPodStatus();
  } catch (e: any) {
    error.value = operatorErrorMessage(e, t, 'Failed to load workloads');
  } finally {
    loading.value = false;
  }
}

async function retryConnection() {
  loading.value = true;
  await checkOperatorConnection(true);
  operatorError.value = getConnectionError();
  if (!operatorError.value) await refresh();
  else loading.value = false;
}

async function silentRefresh() {
  if (loading.value) return;
  // The banner is up: re-check the connection instead of polling, and reload
  // once the operator is back so the banner clears.
  if (operatorError.value) {
    if (await recheckOperatorConnection()) await refresh();

    return;
  }
  try {
    const wlResult = await listAIWorkloads();

    // A response without items is a bad poll, not "everything was deleted";
    // keep the last list so an open detail drawer doesn't close.
    if (!wlResult.items) return;
    workloads.value = wlResult.items;
    void refreshPodStatus();
  } catch (e) {
    // The operator stopped answering: show the banner, which the branch above
    // clears once it is back. Other errors stay silent; the user can use the
    // Refresh button.
    if (isOperatorUnreachable(e)) operatorError.value = OPERATOR_UNREACHABLE;
  }
}

let pollTimer: ReturnType<typeof setInterval> | null = null;

onMounted(() => {
  refresh();
  pollTimer = setInterval(silentRefresh, 10_000);
});

onUnmounted(() => {
  if (pollTimer) clearInterval(pollTimer);
});

// ── Delete ─────────────────────────────────────────────────────────────────────
function openDeleteModal(w: AIWorkload) {
  deleteModal.name      = w.metadata.name;
  deleteModal.namespace = w.metadata.namespace;
  deleteModal.display   = w.spec.displayName || w.metadata.name;
  deleteModal.workload  = w;
  deleteModal.show      = true;
}

async function executeDelete() {
  if (!deleteModal.workload) return;
  deleteModal.deleting = true;
  try {
    await uninstallWorkload(vm.$store, deleteModal.workload);
    workloads.value = workloads.value.filter(
      w => !(w.metadata.name === deleteModal.name && w.metadata.namespace === deleteModal.namespace),
    );
    deleteModal.show = false;
  } catch (e: any) {
    error.value = operatorErrorMessage(e, t, 'Failed to delete workload');
    deleteModal.show = false;
  } finally {
    deleteModal.deleting = false;
  }
}

// ── Manage (App) ───────────────────────────────────────────────────────────────
function onManage(w: AIWorkload) {
  const slug = w.spec.source.app?.chartName || '';
  router.push({
    name:   `c-cluster-${ PRODUCT }-manage`,
    params: { cluster, slug },
    query:  {
      instanceName:      w.metadata.name,
      instanceNamespace: w.metadata.namespace,
      instanceCluster:   w.spec.targetClusters?.[0] || 'local',
      deployStrategy:    w.spec.deployStrategy || 'Helm',
    },
  });
}

// ── Customize (Blueprint) ────────────────────────────────────────────────────
function onCustomize(w: AIWorkload) {
  router.push({
    name:   `c-cluster-${ PRODUCT }-blueprint-manage`,
    params: { cluster },
    query:  {
      name:              w.spec.source.blueprint?.name || '',
      version:           w.spec.source.blueprint?.version || '',
      instanceName:      w.metadata.name,
      instanceNamespace: w.metadata.namespace,
      instanceCluster:   w.spec.targetClusters?.[0] || 'local',
      deployStrategy:    w.spec.deployStrategy || 'FleetBundle',
    },
  });
}

// ── Upgrade (Blueprint) ────────────────────────────────────────────────────────
function openUpgradeModal(w: AIWorkload) {
  upgradeModal.workload         = w;
  upgradeModal.selectedVersion  = w.spec.source.blueprint?.version || '';
  upgradeModal.upgrading        = false;
  upgradeModal.advancedEditable = false;
  upgradeError.value            = null;
  upgradeModal.show             = true;
  void getCapabilities().then((caps) => {
    upgradeModal.advancedEditable = caps?.advancedCustomization === true;
  }).catch((e) => {
    console.warn('[SUSE-AI] Advanced customization disabled (capabilities unavailable):', e);
  });
}

async function executeUpgrade() {
  if (!upgradeModal.workload || !upgradeBlueprint.value || !upgradeModal.valid || !upgradeSharedValid.value || upgradeTargetBlocked.value || upgradeModal.step !== 'review') return;
  upgradeError.value = null;
  const w = upgradeModal.workload;
  upgradeModal.upgrading = true;
  try {
    await upgradeAIWorkload(w.metadata.namespace, w.metadata.name, upgradeModal.selectedVersion, upgradeModal.values);
    upgradeModal.show = false;
    await refresh();
  } catch (e: any) {
    upgradeError.value = operatorErrorMessage(e, t);
  } finally {
    upgradeModal.upgrading = false;
  }
}

function rollbackAllowed(w: AIWorkload): boolean {
  const name = w.spec.source.blueprint?.name || '';

  return canRollback(w, [
    findBlueprint(blueprints.value, name, w.spec.source.blueprint?.version || ''),
    findBlueprint(blueprints.value, name, w.status?.deployedSource?.version || ''),
  ]);
}

function rollbackDisabledReason(w: AIWorkload): string | undefined {
  if (rollbackAllowed(w)) return undefined;
  if (rollbackBelowMinimumSafe(w)) {
    return t('suseai.workloads.rollbackBelowMinimumSafe', 'Rollback is disabled: a version whose Blueprint disables rollback has started deploying. Use {version} or newer.', { version: rollbackFloor(w) });
  }

  return t('suseai.workloads.rollbackDisabled', 'Rollback is disabled for this Blueprint: its upgrades migrate data that older versions can\'t read.');
}

// The operator leaves a component unchanged when its cluster may run a newer
// chart than the blueprint pins, until a Retry approves restoring the pin.
function awaitsRetry(w: AIWorkload): boolean {
  return (w.status?.conditions || []).some((c) => c.type === 'BundleVersionMismatch' && c.status === 'True' && c.reason === 'UnpinnedChartDeployed');
}

function canRetry(w: AIWorkload): boolean {
  const op = w.status?.activeOperation;
  const opInFlight = op?.state === 'InProgress';
  if (opInFlight) return false;
  return w.status?.phase === 'Failed' || w.status?.phase === 'Degraded' || op?.state === 'Failed' || awaitsRetry(w);
}

function openRollbackModal(w: AIWorkload) {
  rollbackModal.workload = w;
  rollbackModal.rolling  = false;
  rollbackModal.show     = true;
}

async function confirmRollback() {
  if (!rollbackModal.workload) return;
  const w = rollbackModal.workload;
  upgradeError.value = null;
  rollbackModal.rolling = true;
  try {
    await rollbackAIWorkload(w.metadata.namespace, w.metadata.name);
    rollbackModal.show = false;
    await refresh();
  } catch (e: any) {
    rollbackModal.show = false;
    upgradeError.value = operatorErrorMessage(e, t);
  } finally {
    rollbackModal.rolling = false;
  }
}

async function doRetry(w: AIWorkload) {
  upgradeError.value = null;
  try {
    await retryAIWorkload(w.metadata.namespace, w.metadata.name);
    await refresh();
  } catch (e: any) {
    // 409 (operation in flight) surfaces here.
    upgradeError.value = operatorErrorMessage(e, t);
  }
}
</script>

<template>
  <main class="main-layout">
    <div class="outlet">
      <header class="fixed-header">
        <h1>Workloads</h1>
        <div class="actions-container">
          <div class="search-box">
            <input
              v-model="search"
              type="search"
              placeholder="Search workloads"
              class="input-sm"
            />
          </div>
          <select v-model="sortBy" class="sort-select form-control-sm" aria-label="Sort workloads">
            <option value="name-asc">{{ t('suseai.common.sort.nameAsc', 'Name (A → Z)') }}</option>
            <option value="name-desc">{{ t('suseai.common.sort.nameDesc', 'Name (Z → A)') }}</option>
            <option value="status">{{ t('suseai.common.sort.statusHealthy', 'Status (healthy first)') }}</option>
            <option value="source">{{ t('suseai.common.sort.source', 'Source (App, Blueprint)') }}</option>
          </select>
          <button class="btn role-secondary ml-auto" @click="refresh" :disabled="loading" type="button">
            <i v-if="loading" class="icon icon-spinner icon-spin" />
            <i v-else class="icon icon-refresh" />
            Refresh
          </button>
        </div>
      </header>

      <OperatorErrorBanner v-if="operatorError" :operator-error="operatorError" @retry="retryConnection" />

      <Banner v-if="error" color="error" class="mb-20">{{ error }}</Banner>

      <Banner v-if="upgradeError" color="error" class="mb-20" @close="upgradeError = null">{{ upgradeError }}</Banner>

      <div class="main-content">
        <!-- Loading state -->
        <div v-if="loading" class="loading-row">
          <i class="icon icon-spinner icon-spin" /> Loading workloads...
        </div>

        <!-- Empty state -->
        <div v-else-if="!filteredWorkloads.length && !error && !operatorError" class="empty-state-content">
          <i class="icon icon-folder-open icon-4x text-muted" />
          <h3>No workloads found</h3>
          <p class="text-muted">Deploy an App or install a Blueprint to see workloads here.</p>
        </div>

        <!-- Workloads table -->
        <div v-else class="workloads-table">
          <table class="table" role="table" aria-label="AI Workloads">
            <thead>
              <tr>
                <th>State</th>
                <th>Name</th>
                <th>Namespace</th>
                <th>Cluster</th>
                <th>Source</th>
                <th>Deploy</th>
                <th>Version</th>
                <th class="text-right">Actions</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="w in filteredWorkloads"
                :key="`${ w.metadata.namespace }/${ w.metadata.name }`"
                class="workload-row"
              >
                <!-- State -->
                <td class="col-state">
                  <BadgeState
                    :color="phaseBadgeColor(w.status?.phase)"
                    :icon="phaseBadgeIcon(w.status?.phase)"
                    :label="w.status?.phase || 'Pending'"
                  />
                  <div
                    v-if="workloadStatusMessage(w)"
                    class="state-message"
                    :class="{ 'is-failed': w.status?.phase === 'Failed' }"
                    :title="workloadStatusMessage(w)"
                  >
                    {{ workloadStatusMessage(w) }}
                  </div>
                  <div
                    v-if="(w.status?.phase === 'Failed' || w.status?.phase === 'Degraded') && unhealthyComponents(w).length"
                    class="failure-detail"
                  >
                    <div v-for="c in unhealthyComponents(w)" :key="c.componentName + '/' + c.clusterId" class="failure-row">
                      <span class="failure-comp">{{ c.componentName }}</span>
                      <span class="failure-cluster">{{ c.clusterId }}</span>
                      <span v-if="c.message" class="failure-msg" :title="c.message">{{ c.message }}</span>
                    </div>
                  </div>
                  <div
                    v-if="w.status?.activeOperation && w.status.activeOperation.state !== 'Succeeded'"
                    class="op-detail"
                  >
                    {{ w.status.activeOperation.type }}: {{ w.status.activeOperation.state }}<span v-if="w.status.activeOperation.reason"> ({{ w.status.activeOperation.reason }})</span>
                  </div>
                  <WorkloadPodStatus :clusters="podStatus[wlKey(w)] || []" />
                </td>

                <!-- Name -->
                <td class="col-name">
                  <a
                    href="#"
                    class="name-primary"
                    :title="t('suseai.pages.workloads.detail.open', 'Show details')"
                    @click.prevent="openDetailPanel(w)"
                  >{{ w.metadata.name }}</a>
                </td>

                <!-- Namespace -->
                <td class="col-namespace">
                  {{ w.metadata.namespace }}
                </td>

                <!-- Cluster -->
                <td class="col-cluster">
                  <ClusterChips
                    :clusters="w.spec.targetClusters || []"
                    :cluster-info="clusters"
                    :show-label="false"
                    :clickable="false"
                  />
                </td>

                <!-- Source -->
                <td class="col-source">
                  <div class="source-badges">
                    <span class="source-type-badge" :class="w.spec.source.sourceType === 'App' ? 'source-app' : 'source-blueprint'">
                      {{ w.spec.source.sourceType }}
                    </span>
                    <span
                      v-if="w.status?.customized && w.spec.source.sourceType === 'Blueprint'"
                      class="badge-customized"
                      :title="t('suseai.workloads.customizedTooltip', 'Workload configuration deviates from the default blueprint definition')"
                    >
                      {{ t('suseai.wizard.labels.customized', 'Customized') }}
                    </span>
                  </div>
                  <div class="source-name">{{ workloadSource(w) }}{{ workloadVersion(w) !== '—' ? '-' + workloadVersion(w) : '' }}</div>
                </td>

                <!-- Deploy strategy -->
                <td class="col-deploy">
                  <span class="deploy-badge">{{ w.spec.deployStrategy || 'Helm' }}</span>
                </td>

                <!-- Version -->
                <td class="col-version">
                  {{ workloadVersion(w) }}
                </td>

                <!-- Actions -->
                <td class="col-actions text-right">
                  <div class="btn-group">
                    <!-- Open in Rancher (type-aware) -->
                    <RancherLinkCell
                      :link="linksFor(w).primary"
                      :open-label="w.spec.source.sourceType === 'App'
                        ? t('suseai.workloads.viewApp', 'Open app in Rancher')
                        : t('suseai.workloads.viewNamespace', 'View namespace in Rancher')"
                      trigger-class="btn btn-sm role-secondary"
                    >
                      <i class="icon icon-external-link" />
                      <span>{{ t('suseai.workloads.openInRancher', 'Open in Rancher') }}</span>
                    </RancherLinkCell>

                    <!-- App workload: Manage -->
                    <button
                      v-if="w.spec.source.sourceType === 'App'"
                      class="btn btn-sm role-secondary equal-action"
                      :disabled="w.status?.phase !== 'Running'"
                      @click="onManage(w)"
                      type="button"
                    >
                      <i class="icon icon-edit" />
                      <span>Manage</span>
                    </button>

                    <!-- Blueprint workload: Upgrade -->
                    <button
                      v-else
                      class="btn btn-sm role-secondary equal-action"
                      :disabled="false"
                      @click="openUpgradeModal(w)"
                      type="button"
                    >
                      <i class="icon icon-upload" />
                      <span>Upgrade</span>
                    </button>

                    <!-- Blueprint workload: Manage -->
                    <button
                      v-if="w.spec.source.sourceType === 'Blueprint'"
                      class="btn btn-sm role-secondary"
                      :disabled="w.status?.activeOperation?.state === 'InProgress'"
                      @click="onCustomize(w)"
                      type="button"
                    >
                      <i class="icon icon-edit" />
                      Manage
                    </button>

                    <!-- Blueprint workload: Roll Back -->
                    <button
                      v-if="w.spec.source.sourceType === 'Blueprint' && hasRollbackTarget(w)"
                      class="btn btn-sm role-secondary"
                      :disabled="!rollbackAllowed(w)"
                      :title="rollbackDisabledReason(w)"
                      @click="openRollbackModal(w)"
                      type="button"
                    >
                      <i class="icon icon-history" />
                      Roll Back
                    </button>

                    <!-- Blueprint workload: Retry -->
                    <button
                      v-if="w.spec.source.sourceType === 'Blueprint' && canRetry(w)"
                      class="btn btn-sm role-secondary"
                      @click="doRetry(w)"
                      type="button"
                    >
                      <i class="icon icon-refresh" />
                      Retry
                    </button>

                    <!-- Delete (both types) -->
                    <button
                      class="btn btn-sm role-secondary text-error"
                      @click="openDeleteModal(w)"
                      type="button"
                    >
                      <i class="icon icon-delete" />
                      <span>Delete</span>
                    </button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>

    <!-- Delete confirmation modal -->
    <AppModal v-if="deleteModal.show" :click-to-close="true" :width="480" @close="deleteModal.show = false">
      <div class="modal-body">
        <h3>Delete Workload</h3>
        <p>
          Delete <strong>{{ deleteModal.display }}</strong> from namespace
          <code>{{ deleteModal.namespace }}</code>?
        </p>
        <p class="text-muted modal-warning">
          All associated resources on the target clusters — Fleet bundles, HelmOps,
          and Helm releases — will be removed. This action cannot be undone.
        </p>
        <div class="modal-buttons">
          <button class="btn role-secondary" @click="deleteModal.show = false" type="button">Cancel</button>
          <button
            class="btn role-primary btn-danger"
            @click="executeDelete"
            :disabled="deleteModal.deleting"
            type="button"
          >
            <i v-if="deleteModal.deleting" class="icon icon-spinner icon-spin" />
            Delete
          </button>
        </div>
      </div>
    </AppModal>

    <!-- Blueprint upgrade modal -->
    <AppModal v-if="upgradeModal.show" :click-to-close="!upgradeModal.upgrading" :width="960" @close="upgradeModal.show = false">
      <div class="modal-body">
        <h3>{{ t('suseai.wizard.questions.upgradeTitle', 'Upgrade Blueprint Workload') }}</h3>
        <Banner v-if="upgradeError" color="error">{{ upgradeError }}</Banner>
        <p>
          <strong>{{ upgradeModal.workload?.spec.displayName }}</strong>
        </p>

        <div class="field-row">
          <label class="field-label">Current version</label>
          <span class="field-value">v{{ upgradeModal.workload?.spec.source.blueprint?.version }}</span>
        </div>

        <div class="field-row">
          <LabeledSelect
            v-model:value="upgradeModal.selectedVersion"
            label="Target version"
            :options="upgradeVersionSelectOptions"
            :clearable="false"
            :disabled="upgradeModal.upgrading"
          />
        </div>

        <Banner v-if="!upgradeBlueprint" color="error">
          {{ t('suseai.wizard.questions.targetUnavailable', 'The target Blueprint is unavailable. Reload the catalog before upgrading.') }}
        </Banner>
        <Banner v-if="removedUpgradeComponents.length" color="warning">
          {{ t('suseai.wizard.questions.removedComponents', 'These components and their overrides are removed in the target version:') }}
          {{ removedUpgradeComponents.join(', ') }}
        </Banner>
        <BlueprintQuestionsStep
          v-if="upgradeBlueprint && upgradeSharedQuestions && upgradeModal.step === 'setup'"
          :key="`setup-${upgradeBlueprint.metadata.name}`"
          :questions="upgradeSharedQuestions"
          :components="upgradeBlueprint.spec.components"
          :existing-values="upgradeModal.workload?.spec.componentValues || []"
          :model-value="upgradeModal.values"
          :target-namespace="upgradeModal.workload?.spec.targetNamespace || ''"
          mode="manage"
          @update:model-value="upgradeModal.values = $event"
          @update:valid="upgradeModal.sharedEditorValid = $event"
        />
        <BlueprintCustomizeStep
          v-else-if="upgradeBlueprint && upgradeModal.step === 'configure'"
          :key="upgradeBlueprint.metadata.name"
          :components="upgradeBlueprint.spec.components"
          :model-value="upgradeModal.values"
          :target-namespace="upgradeModal.workload?.spec.targetNamespace || ''"
          :running-components="upgradeModal.workload?.status?.componentStatuses?.map((status) => status.componentName) || []"
          :status="upgradeModal.workload?.status"
          :advanced-editable="upgradeModal.advancedEditable"
          mode="manage"
          @update:model-value="upgradeModal.values = $event"
          @update:valid="upgradeModal.valid = $event"
        />
        <BlueprintInstallReviewStep
          v-else-if="upgradeBlueprint && upgradeModal.workload && upgradeModal.step === 'review'"
          :workload-name="upgradeModal.workload.metadata.name"
          :namespace="upgradeModal.workload.spec.targetNamespace"
          :display-name="upgradeBlueprint.spec.displayName"
          :version="upgradeModal.selectedVersion"
          :component-count="upgradeBlueprint.spec.components.length"
          :deploy-type="upgradeModal.workload.spec.deployStrategy || 'FleetBundle'"
          :clusters="upgradeModal.workload.spec.targetClusters || []"
          :components="upgradeBlueprint.spec.components"
          :component-values="upgradeModal.values"
        />

        <p class="text-muted modal-note">
          This upgrades the deployed release only. It does not run data migrations, CRD
          schema/storage-version conversions, or other application-level upgrade steps —
          please make sure any required manual steps are completed. We strongly recommend
          taking backups (e.g. of your CRs) before upgrading, in case you need to roll back.
        </p>

        <div class="modal-buttons">
          <button class="btn role-secondary" :disabled="upgradeModal.upgrading" @click="upgradeModal.show = false" type="button">Cancel</button>
          <button
            v-if="upgradeModal.step === 'review' || (upgradeModal.step === 'configure' && upgradeSharedQuestions)"
            class="btn role-secondary"
            :disabled="upgradeModal.upgrading"
            @click="upgradeModal.step = upgradeModal.step === 'review' ? 'configure' : 'setup'"
            type="button"
          >
            {{ t('suseai.wizard.questions.back', 'Back') }}
          </button>
          <button v-if="upgradeModal.step === 'setup'" class="btn role-primary" :disabled="!upgradeSharedValid || !upgradeBlueprint || upgradeTargetBlocked" @click="upgradeModal.step = 'configure'" type="button">
            {{ t('suseai.wizard.steps.configuration', 'Configuration') }}
          </button>
          <button v-else-if="upgradeModal.step === 'configure'" class="btn role-primary" :disabled="!upgradeModal.valid || !upgradeSharedValid || !upgradeBlueprint || upgradeTargetBlocked" @click="upgradeModal.step = 'review'" type="button">
            {{ t('suseai.wizard.steps.review', 'Review') }}
          </button>
          <button
            v-else
            class="btn role-primary"
            @click="executeUpgrade"
            :disabled="upgradeModal.upgrading || upgradeTargetBlocked || !upgradeModal.valid || !upgradeSharedValid || !upgradeBlueprint || (upgradeModal.selectedVersion === upgradeModal.workload?.spec.source.blueprint?.version && upgradeModal.workload?.status?.phase === 'Running')"
            type="button"
          >
            <i v-if="upgradeModal.upgrading" class="icon icon-spinner icon-spin" />
            Upgrade
          </button>
        </div>
      </div>
    </AppModal>

    <!-- Blueprint rollback confirmation modal -->
    <AppModal v-if="rollbackModal.show" :click-to-close="true" :width="480" @close="rollbackModal.show = false">
      <div class="modal-body">
        <h3>Roll Back Blueprint Workload</h3>
        <p>
          <strong>{{ rollbackModal.workload?.spec.displayName || rollbackModal.workload?.metadata.name }}</strong>
          in namespace <code>{{ rollbackModal.workload?.metadata.namespace }}</code>
        </p>

        <div class="field-row">
          <label class="field-label">Current version</label>
          <span class="field-value">v{{ rollbackModal.workload?.spec.source.blueprint?.version }}</span>
        </div>

        <div class="field-row">
          <label class="field-label">Roll back to</label>
          <span class="field-value">v{{ rollbackModal.workload?.status?.deployedSource?.version }}</span>
        </div>

        <p class="text-muted modal-warning">
          The workload will be redeployed at the last certified version
          (v{{ rollbackModal.workload?.status?.deployedSource?.version }}).
        </p>

        <p class="text-muted modal-note">
          This redeploys the previously certified version. It does not undo data
          migrations, CRD schema/storage-version conversions, or other manual changes
          made after the original deployment — please revert those yourself before
          rolling back.
        </p>

        <div class="modal-buttons">
          <button class="btn role-secondary" @click="rollbackModal.show = false" type="button">Cancel</button>
          <button
            class="btn role-primary"
            @click="confirmRollback"
            :disabled="rollbackModal.rolling"
            type="button"
          >
            <i v-if="rollbackModal.rolling" class="icon icon-spinner icon-spin" />
            Roll Back
          </button>
        </div>
      </div>
    </AppModal>
  </main>
</template>

<style lang="scss" scoped>
.fixed-header {
  margin-bottom: 30px;

  h1 { margin: 0 0 16px; }

  .actions-container {
    display: flex;
    align-items: center;
    gap: 12px;

    .search-box .input-sm {
      width: 240px;
      height: 32px;
      padding: 0 12px;
      border: 1px solid var(--border);
      border-radius: var(--border-radius);
      background: var(--input-bg);
      color: var(--body-text);
      font-size: 14px;
    }

    .sort-select {
      height: 30px;
      padding: 0 6px 0 8px;
      border: 1px solid var(--border);
      border-radius: var(--border-radius);
      background: var(--input-bg);
      color: var(--body-text);
      font-size: 13px;
      width: auto;
    }
    .ml-auto { margin-left: auto; }
  }
}

.loading-row {
  display: flex;
  align-items: center;
  gap: 8px;
  color: var(--muted);
  padding: 40px 0;
  font-size: 14px;
}

.workloads-table {
  .table {
    width: 100%;
    border-collapse: collapse;
    background: var(--body-bg);
    border: 1px solid var(--border);
    border-radius: 8px;
    overflow: hidden;

    th {
      background: var(--sortable-table-header-bg);
      color: var(--body-text);
      padding: 12px;
      text-align: left;
      font-weight: 600;
      font-size: 13px;
      border-bottom: 1px solid var(--border);

      &.text-right { text-align: right; }
    }

    td {
      padding: 12px;
      border-bottom: 1px solid var(--border);
      vertical-align: middle;

      &.text-right { text-align: right; }
    }

    tr:last-child td { border-bottom: none; }

    .workload-row {
      transition: background-color 0.15s ease;
      &:hover { background: var(--sortable-table-accent-bg); }
    }
  }
}


// Name column
.col-name {
  // Rendered as a link (theme link colour) that opens the detail drawer.
  .name-primary { font-weight: 600; }
}

// Source column
.col-source {
  .source-badges {
    display: flex;
    align-items: center;
    gap: 6px;
    margin-bottom: 3px;
  }

  .source-type-badge {
    display: inline-block;
    padding: 2px 7px;
    border-radius: 10px;
    font-size: 10px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.04em;

    &.source-app       { background: var(--info-banner-bg);    color: var(--info);    }
    &.source-blueprint { background: var(--accent-btn);        color: var(--body-text); border: 1px solid var(--border); }
  }

  .badge-customized {
    display: inline-block;
    font-size: 10px;
    font-weight: 600;
    color: var(--primary);
    border: 1px solid var(--primary);
    border-radius: 10px;
    padding: 1px 6px;
    line-height: 14px;
  }

  .source-name { font-size: 12px; color: var(--muted); font-family: monospace; }
}

// Deploy badge
.deploy-badge {
  display: inline-block;
  padding: 2px 7px;
  border-radius: 10px;
  font-size: 11px;
  font-weight: 500;
  background: var(--accent-btn);
  border: 1px solid var(--border);
  color: var(--body-text);
}

// Actions
.btn-group {
  display: flex;
  align-items: center;
  gap: 4px;
  justify-content: flex-end;
}

// Modal
.modal-body {
  padding: 24px;

  h3 { margin: 0 0 16px; font-size: 18px; font-weight: 600; }

  p { margin: 0 0 12px; }

  .modal-warning {
    font-size: 13px;
    padding: 10px 12px;
    background: var(--warning-banner-bg);
    border-radius: 4px;
    border-left: 3px solid var(--warning);
  }

  .modal-note {
    font-size: 12px;
    font-style: italic;
    opacity: 0.85;
  }

  .modal-buttons {
    display: flex;
    gap: 12px;
    justify-content: flex-end;
    margin-top: 20px;
  }
}

.field-row {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 16px;

  .field-label { font-weight: 500; font-size: 14px; min-width: 120px; }
  .field-value { font-family: monospace; font-size: 14px; color: var(--muted); }
}


// Empty state
.empty-state-content {
  display: flex;
  flex-direction: column;
  align-items: center;
  text-align: center;
  padding: 60px 20px;

  .icon-4x { font-size: 64px; opacity: 0.5; margin-bottom: 20px; }
  h3 { margin: 0 0 12px; font-size: 20px; }
  p  { color: var(--muted); }
}

.mb-20 { margin-bottom: 20px; }
.ml-5  { margin-left: 5px; }
.text-muted { color: var(--muted); }

.text-right { text-align: right; }

// `:deep` reaches the "Open in Rancher" trigger inside the RancherLinkCell child.
.btn,
:deep(.rancher-link-cell .btn) {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 0 14px;
  height: 32px;
  border-radius: 6px;
  font-weight: 500;
  font-size: 13px;
  cursor: pointer;
  border: 1px solid;
  transition: all 0.15s ease;

  &.btn-sm { height: 28px; padding: 0 12px; font-size: 12px; }

  &.role-primary {
    background: var(--primary);
    border-color: var(--primary);
    color: var(--primary-text);

    &.btn-danger { background: var(--error); border-color: var(--error); }
    &:disabled   { opacity: 0.6; cursor: not-allowed; }
  }

  &.role-secondary {
    background: var(--body-bg);
    border-color: var(--border);
    color: var(--body-text);

    &.text-error { color: var(--error); }

    // Override Rancher's global `.btn[disabled]` recolor: keep the border and
    // let opacity convey the disabled state.
    &:disabled,
    &[disabled] {
      opacity: 0.6;
      cursor: not-allowed;
      background: var(--body-bg);
      border: 1px solid var(--border);
      color: var(--body-text);
    }

    // Keep the border on focus; Rancher's global rule sets `border: 0`, shrinking it.
    &.btn-sm:focus,
    &.btn-sm.focused { border: 1px solid var(--border); }
  }

  // The disabled "Open in Rancher" trigger is a <span>, so `:disabled` can't
  // match it; RancherLinkCell marks it `.rl-disabled` instead.
  &.rl-disabled { opacity: 0.6; cursor: not-allowed; }

  .icon-spin { animation: spin 1s linear infinite; }
}

// Shared min-width so the Manage/Upgrade labels line up across rows.
.btn.equal-action {
  min-width: 96px;
  justify-content: center;
}

// Zero Rancher's global icon `margin-right` on row buttons so their spacing is
// the flex `gap` alone; the `:deep` variant covers the RancherLinkCell trigger.
.btn-group .btn .icon,
.btn-group :deep(.rancher-link-cell .btn) .icon { margin-right: 0; }

@keyframes spin { from { transform: rotate(0deg); } to { transform: rotate(360deg); } }

.state-message {
  margin-top: 4px;
  font-size: 12px;
  color: var(--muted, #6b7280);
  max-width: 240px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

/* Red only once actually failed; Pending messages stay muted. */
.state-message.is-failed {
  color: var(--error, #dc2626);
}

.failure-detail { margin-top: 4px; font-size: 12px; }
.failure-row    { display: flex; gap: 8px; align-items: baseline; }
.failure-comp   { font-weight: 600; }
.failure-cluster{ opacity: 0.7; }
.failure-msg    { opacity: 0.9; max-width: 320px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.op-detail      { margin-top: 2px; font-size: 12px; opacity: 0.8; }
</style>

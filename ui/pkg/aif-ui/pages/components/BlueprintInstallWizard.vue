<script lang="ts" setup>
import { ref, computed, watch, onMounted, getCurrentInstance } from 'vue';
import { useT } from '../../composables/useT';
import { provideKustomizeDrafts } from '../../composables/useKustomizeDrafts';
import { Banner } from '@components/Banner';
import Loading from '@shell/components/Loading';
import BlueprintInstallBasicInfoStep from './wizard/BlueprintInstallBasicInfoStep.vue';
import TargetStep                    from './wizard/TargetStep.vue';
import BlueprintQuestionsStep        from './wizard/BlueprintQuestionsStep.vue';
import BlueprintCustomizeStep        from './wizard/BlueprintCustomizeStep.vue';
import BlueprintTelemetry from './wizard/BlueprintTelemetry.vue';
import { useBlueprintTelemetry } from '../../composables/useBlueprintTelemetry';
import { supportsTelemetry } from '../../utils/blueprint-telemetry';
import BlueprintInstallReviewStep    from './wizard/BlueprintInstallReviewStep.vue';
import InstallProgressModal, { type ClusterInstallProgress } from './wizard/InstallProgressModal.vue';
import { getBlueprint, blueprintCRName, slugifyBlueprintName } from '../../utils/blueprint-api';
import {
  createAIWorkload, updateAIWorkload, listAIWorkloads, getRegistryStatus, getCapabilities,
} from '../../utils/operator-api';
import { operatorErrorMessage } from '../../utils/operator-config';
import {
  missingCredentialsForBlueprint, existingReleasesByComponent, type RequiredCredential,
} from '../../utils/blueprint-preflight';
import { listCatalogApps } from '../../services/cluster-service';
import { crNameForCluster, defaultInstallNamespace } from '../../utils/workload-name';
import { useFleetGitConfigured } from '../../composables/useFleetGitConfigured';
import { useClusterDisplayNames } from '../../composables/useClusterDisplayNames';
import type { Blueprint } from '../../types/blueprint-types';
import type { AppCRD } from '../../types/rancher-types';
import type { AIWorkloadDeployStrategy, ComponentValueOverride, RegistryStatus, AIWorkloadStatus } from '../../types/aiworkload-types';
import { PRODUCT } from '../../config/suseai';
import { sharedQuestionErrors } from '../../utils/blueprint-questions';
import { seedComponentValues } from '../../utils/blueprint-customize';

interface Props {
  blueprintName:    string;
  blueprintVersion: string;
  mode?:            'install' | 'manage';
}
const props   = withDefaults(defineProps<Props>(), { mode: 'install' });
const vm      = getCurrentInstance()!.proxy as any;
const store   = vm.$store;
const router  = vm.$router;
const route   = vm.$route;

const t = useT();
// Steps unmount on navigation; overlay drafts outlive them here.
provideKustomizeDrafts();
const cluster = (route?.params?.cluster as string) || '_';

const loading     = ref(true);
const submitting  = ref(false);
const error       = ref<string | null>(null);
const blueprint   = ref<Blueprint | null>(null);
const currentStep = ref(0);
const hasSharedQuestions = computed(() => !!blueprint.value?.spec.questions?.questions?.length);
const configurationIndex = computed(() => hasSharedQuestions.value ? 3 : 2);
const reviewIndex = computed(() => configurationIndex.value + 1);
const workloadName = ref('');
const namespace    = ref('');
const clusters     = ref<string[]>([]);
const deployType   = ref<AIWorkloadDeployStrategy>('FleetBundle');
const initialComponentValues = ref<ComponentValueOverride[]>([]);
const componentValues = ref<ComponentValueOverride[]>([]);
const componentValuesValid = ref(true);
const telemetrySupported = computed(() => supportsTelemetry(blueprint.value));
const { choices, available, valid: telemetryValid, check, update, forTarget } = useBlueprintTelemetry(
  store, telemetrySupported, computed(() => currentStep.value === reviewIndex.value),
  clusters, namespace, componentValues, props.mode === 'manage',
);
// The open shared form's own state (an unparseable YAML draft); the answers
// themselves are checked from componentValues, which Configuration can also change.
const sharedEditorValid = ref(true);
const sharedQuestionsValid = computed(() => !hasSharedQuestions.value || (sharedEditorValid.value && !sharedQuestionErrors(
  blueprint.value!.spec.questions!, blueprint.value!.spec.components,
  seedComponentValues(blueprint.value!.spec.components, componentValues.value), store.getters,
).length));
const runningComponentNames = ref<string[]>([]);
const workloadStatus = ref<AIWorkloadStatus | undefined>(undefined);
const { fleetGitConfigured, fetchFleetGitConfigured } = useFleetGitConfigured();
const { clusterNames, clusterDisplayName, loadClusterDisplayNames } = useClusterDisplayNames(store);

watch(fleetGitConfigured, (configured) => {
  if (!configured && deployType.value === 'GitOps') {
    deployType.value = 'FleetBundle';
  }
}, { immediate: true });

const showProgressModal = ref(false);
const installProgress   = ref<ClusterInstallProgress[]>([]);

const registryStatus = ref<RegistryStatus | null>(null);
// Fail closed: false until the operator confirms, including for an older
// operator without the endpoint (it would drop install-time overlays).
const advancedEditable = ref(false);
// missingCreds recomputes as componentValues changes so excluding a component
// (e.g. the only one that needs NVIDIA credentials) drops its credential
// requirement immediately, instead of freezing the mount-time component list.
const missingCreds = computed(() => {
  const enabledComponents = (blueprint.value?.spec.components || []).filter((c) => {
    const override = componentValues.value.find((ov) => ov.componentName === c.chartName);
    return override?.enabled !== false;
  });
  return missingCredentialsForBlueprint(enabledComponents, registryStatus.value);
});

// Install mode only: in manage mode the workload's own releases would match.
// Fetched once per newly selected cluster; a superseded fetch is dropped.
const appsByCluster = ref<Record<string, AppCRD[]>>({});
let appsFetchSeq = 0;
watch(clusters, async (ids) => {
  if (props.mode !== 'install') return;
  const missing = ids.filter((id) => !(id in appsByCluster.value));
  if (!missing.length) return;
  const seq = ++appsFetchSeq;
  const lists = await Promise.all(missing.map((id) => listCatalogApps(store, id).catch((): AppCRD[] => [])));
  if (seq === appsFetchSeq) {
    appsByCluster.value = { ...appsByCluster.value, ...Object.fromEntries(missing.map((id, i) => [id, lists[i]])) };
  }
});
const existingReleases = computed(() => existingReleasesByComponent(
  blueprint.value?.spec.components || [],
  Object.fromEntries(clusters.value.map((id) => [id, appsByCluster.value[id] || []])),
));

const CRED_LABELS: Record<RequiredCredential, string> = {
  applicationCollection: 'Application Collection',
  suseRegistry:          'SUSE Registry',
  nvidia:                'NVIDIA',
};

const wizardSteps = computed(() => [
  { label: t('suseai.wizard.steps.basicInfo', 'Basic Information'),     ready: true },
  { label: t('suseai.wizard.steps.targetCluster', 'Target Cluster'),    ready: workloadName.value.trim() !== '' && namespace.value !== '' },
  ...(hasSharedQuestions.value ? [
    { label: t('suseai.wizard.steps.blueprintQuestions', 'Blueprint Setup'), ready: true },
  ] : []),
  { label: t('suseai.wizard.steps.configuration', 'Configuration'),     ready: !hasSharedQuestions.value || sharedQuestionsValid.value },
  { label: t('suseai.wizard.steps.review', 'Review'),                   ready: clusters.value.length > 0 && componentValuesValid.value && (!hasSharedQuestions.value || sharedQuestionsValid.value) },
]);

const missingCredsLabel = computed(() =>
  missingCreds.value.map((c) => CRED_LABELS[c]).join(', '),
);

onMounted(async () => {
  // Not awaited: names are only needed by the review step and progress modal.
  void loadClusterDisplayNames();
  void getCapabilities().then((caps) => {
    advancedEditable.value = caps?.advancedCustomization === true;
  }).catch((e) => {
    console.warn('[SUSE-AI] Advanced customization disabled (capabilities unavailable):', e);
  });
  try {
    const crName = blueprintCRName(props.blueprintName, props.blueprintVersion);
    blueprint.value = await getBlueprint(crName);

    if (props.mode === 'manage') {
      await loadExistingWorkload();
    } else {
      const slug = slugifyBlueprintName(props.blueprintName);
      workloadName.value = slug;
      namespace.value    = defaultInstallNamespace(slug);
      initialComponentValues.value = [];
      componentValues.value = [];
    }

    try {
      // Read the operator's registry status (spec refs + well-known secrets)
      // so the pre-flight matches what the operator can actually create.
      registryStatus.value = await getRegistryStatus();
    } catch (e) {
      // If the status can't be read, don't block — the operator status is the
      // backstop. Log for diagnosis.
      console.warn('[SUSE-AI] Pre-flight credential check skipped (registry status unavailable):', e);
      registryStatus.value = null;
    }
  } catch (e: any) {
    error.value = operatorErrorMessage(e, t, 'Failed to load blueprint');
  } finally {
    loading.value = false;
  }

  await fetchFleetGitConfigured();
});

async function loadExistingWorkload() {
  const query = route?.query || {};
  const instanceName      = (query.instanceName as string) || '';
  const instanceNamespace = (query.instanceNamespace as string) || '';
  const { items } = await listAIWorkloads();
  const workload = items.find(
    (w) => w.metadata.name === instanceName && w.metadata.namespace === instanceNamespace,
  );
  if (!workload) {
    error.value = `Deployment "${instanceName}" not found in namespace "${instanceNamespace}".`;
    return;
  }
  workloadName.value    = workload.metadata.name;
  namespace.value       = workload.metadata.namespace;
  clusters.value        = workload.spec.targetClusters || [];
  deployType.value      = (workload.spec.deployStrategy as AIWorkloadDeployStrategy) || 'FleetBundle';
  workloadStatus.value  = workload.status;
  const existing = workload.spec.componentValues || [];
  initialComponentValues.value = JSON.parse(JSON.stringify(existing));
  componentValues.value = JSON.parse(JSON.stringify(existing));
  runningComponentNames.value = Array.from(new Set((workload.status?.componentStatuses || []).map((s) => s.componentName)));
}

function nextStep() {
  if (currentStep.value < reviewIndex.value && wizardSteps.value[currentStep.value + 1].ready) currentStep.value++;
}
function previousStep() {
  if (currentStep.value > 0) currentStep.value--;
}
function onCancel() {
  router.push({ name: `c-cluster-${ PRODUCT }-blueprints`, params: { cluster } });
}

const DNS_LABEL = /^[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$|^[a-z0-9]$/;

async function onInstall() {
  if (!blueprint.value || !telemetryValid.value || !componentValuesValid.value || (hasSharedQuestions.value && !sharedQuestionsValid.value)) return;

  if (missingCreds.value.length > 0 && props.mode === 'install') {
    error.value = `Missing credentials for: ${ missingCreds.value.map((c) => CRED_LABELS[c]).join(', ') }. Configure them in Settings before installing.`;
    return;
  }

  if (props.mode === 'manage') {
    submitting.value = true;
    error.value      = null;
    try {
      await updateAIWorkload(namespace.value, workloadName.value, {
        displayName: blueprint.value.spec.displayName,
        source: {
          sourceType: 'Blueprint',
          blueprint: { name: props.blueprintName, version: props.blueprintVersion },
        },
        targetNamespace: namespace.value,
        targetClusters:  clusters.value,
        deployStrategy:  deployType.value,
        componentValues: forTarget(clusters.value[0]),
      });
      router.push({ name: `c-cluster-${ PRODUCT }-workloads`, params: { cluster } });
    } catch (e: any) {
      error.value = operatorErrorMessage(e, t, 'Failed to save changes');
    } finally {
      submitting.value = false;
    }
    return;
  }

  if (!DNS_LABEL.test(workloadName.value)) {
    error.value = 'Deployment name must be lowercase alphanumeric and hyphens only, 1–63 characters, and must start and end with a letter or digit.';
    return;
  }

  submitting.value = true;
  error.value      = null;

  // One AIWorkload CR per selected cluster. CR name = `<release>-<clusterId>`
  // so two installs of the same blueprint to different clusters never collide
  // on (namespace, name); the user-visible release name stays the same.
  const targets = clusters.value.map((clusterId) => ({
    clusterId,
    crName: crNameForCluster(workloadName.value, clusterId),
    overrides: forTarget(clusterId),
  }));

  try {
    const { items } = await listAIWorkloads();
    const existingNames = new Set(
      (items || [])
        .filter((w: any) => w?.metadata?.namespace === namespace.value)
        .map((w: any) => w.metadata.name),
    );
    const collisions = targets.filter((t) => existingNames.has(t.crName));
    if (collisions.length > 0) {
      const list = collisions.map((c) => `${workloadName.value} on ${clusterDisplayName(c.clusterId)}`).join(', ');
      error.value = `Already deployed: ${list}. Pick different clusters or manage the existing deployments.`;
      submitting.value = false;
      return;
    }
  } catch (e) {
    console.warn('[SUSE-AI] Could not check for existing deployments (proceeding):', e);
  }

  installProgress.value = targets.map((t) => ({
    clusterId:   t.clusterId,
    clusterName: clusterDisplayName(t.clusterId),
    status:      'installing' as const,
    progress:    10,
    message:     'Creating AIWorkload CR...',
  }));
  showProgressModal.value = true;

  // Create each per-cluster CR independently. One failure doesn't roll back
  // the successful ones — the user can see exactly which cluster(s) failed
  // and retry the wizard for just those.
  const results = await Promise.allSettled(targets.map((t) =>
    createAIWorkload(
      namespace.value,
      t.crName,
      {
        displayName:     blueprint.value!.spec.displayName,
        source: {
          sourceType: 'Blueprint',
          blueprint: {
            name:    props.blueprintName,
            version: props.blueprintVersion,
          },
        },
        targetNamespace: namespace.value,
        targetClusters:  [t.clusterId],
        deployStrategy:  deployType.value,
        componentValues: t.overrides,
      },
      { phase: 'Pending', clusterStatuses: [] },
    ),
  ));

  installProgress.value = installProgress.value.map((p, i) => {
    const r = results[i];
    if (r.status === 'fulfilled') {
      return { ...p, status: 'success', progress: 100, message: 'Scheduled for deployment — operator will create component bundles' };
    }
    const e: any = r.reason;
    const errMsg = e?.status === 409
      ? `A deployment for "${workloadName.value}" already exists on ${clusterDisplayName(p.clusterId)}.`
      : (e?.message || 'Unknown error');
    return { ...p, status: 'failed', message: errMsg, error: errMsg };
  });

  const failed = results.filter((r) => r.status === 'rejected');
  if (failed.length === targets.length) {
    error.value = (failed[0] as PromiseRejectedResult).reason?.message || 'All cluster installs failed';
  } else if (failed.length > 0) {
    error.value = `${failed.length} of ${targets.length} cluster installs failed — see progress for details`;
  }
  submitting.value = false;
}

function onProgressDone() {
  showProgressModal.value = false;
  router.push({ name: `c-cluster-${ PRODUCT }-blueprints`, params: { cluster } });
}
function onProgressCancel() { showProgressModal.value = false; }
</script>

<template>
  <div class="install-steps pt-20 outlet">
    <Loading v-if="loading" />
    <div v-else class="custom-wizard">
      <div class="wizard-header">
        <h1>{{ props.mode === 'install' ? 'Install Blueprint' : 'Manage Blueprint Deployment' }}</h1>
        <p class="text-muted">{{ blueprint?.spec.displayName }} v{{ props.blueprintVersion }}</p>
      </div>

      <div class="wizard-nav">
        <div class="steps-container">
          <div
            v-for="(step, idx) in wizardSteps"
            :key="step.label"
            class="step-item"
            :class="{ active: idx === currentStep, completed: idx < currentStep }"
          >
            <div class="step-number">
              <i v-if="idx < currentStep" class="icon icon-checkmark" />
              <span v-else>{{ idx + 1 }}</span>
            </div>
            <div class="step-label">{{ step.label }}</div>
          </div>
        </div>
      </div>

      <div class="wizard-content-wrapper">
        <Banner v-if="error" color="error" class="mb-20">{{ error }}</Banner>
        <div class="wizard-content">
          <BlueprintInstallBasicInfoStep
            v-if="currentStep === 0"
            :display-name="blueprint?.spec.displayName || ''"
            :version="props.blueprintVersion"
            :component-count="blueprint?.spec.components.length || 0"
            :workload-name="workloadName"
            :namespace="namespace"
            :components="blueprint?.spec.components || []"
            :disabled="props.mode === 'manage'"
            :rollback="blueprint?.spec.rollback"
            @update:workload-name="workloadName = $event"
            @update:namespace="namespace = $event"
          />
          <TargetStep
            v-else-if="currentStep === 1"
            :mode="props.mode"
            :clusters="clusters"
            :deploy-type="deployType"
            :helm-unsupported="true"
            :git-ops-unconfigured="!fleetGitConfigured"
            @update:clusters="clusters = $event"
            @update:deploy-type="deployType = $event"
          />
          <BlueprintQuestionsStep
            v-else-if="hasSharedQuestions && currentStep === 2"
            :questions="blueprint!.spec.questions!"
            :components="blueprint!.spec.components"
            :existing-values="initialComponentValues"
            :model-value="componentValues"
            :target-namespace="namespace"
            :mode="props.mode"
            @update:model-value="componentValues = $event"
            @update:valid="sharedEditorValid = $event"
          />
          <BlueprintCustomizeStep
            v-else-if="currentStep === configurationIndex"
            :components="blueprint?.spec.components || []"
            :existing-values="initialComponentValues"
            :model-value="componentValues"
            :running-components="runningComponentNames"
            :mode="props.mode"
            :status="workloadStatus"
            :existing-releases="existingReleases"
            :cluster-names="clusterNames"
            :advanced-editable="advancedEditable"
            :target-namespace="namespace"
            @update:model-value="componentValues = $event"
            @update:valid="componentValuesValid = $event"
          />
          <div v-else-if="currentStep === reviewIndex">
            <Banner
              v-if="missingCreds.length"
              color="error"
              class="mb-20"
            >
              This blueprint needs credentials that aren't configured: {{ missingCredsLabel }}. Configure them in
              <router-link :to="{ name: `c-cluster-${ PRODUCT }-settings`, params: { cluster } }">
                Settings
              </router-link>, then return to install.
            </Banner>
            <section
              v-if="telemetrySupported"
              class="mb-20"
            >
              <h3>{{ t('suseai.telemetry.title', 'Observability') }}</h3>
              <p>
                {{ available ? t('suseai.telemetry.description', 'Check each destination before installing.')
                  : t('suseai.telemetry.multi', 'Manage shared telemetry in component values.') }}
              </p>
              <BlueprintTelemetry
                v-for="(choice, id) in choices"
                :key="id"
                :name="clusterDisplayName(id)"
                :choice="choice"
                :values="componentValues"
                :manage="props.mode === 'manage'"
                :disabled="submitting"
                @check="check(id)"
                @change="update(id, $event)"
              />
            </section>
            <BlueprintInstallReviewStep
              :workload-name="workloadName"
              :namespace="namespace"
              :display-name="blueprint?.spec.displayName || ''"
              :version="props.blueprintVersion"
              :component-count="blueprint?.spec.components.length || 0"
              :deploy-type="deployType"
              :clusters="clusters"
              :cluster-names="clusterNames"
              :components="blueprint?.spec.components || []"
              :component-values="componentValues"
              :rollback="blueprint?.spec.rollback"
            />
          </div>
        </div>
      </div>

      <div class="wizard-buttons-fixed">
        <button v-if="currentStep > 0" class="btn role-secondary" @click="previousStep">Previous</button>
        <div class="flex-spacer" />
        <button class="btn role-secondary mr-10" @click="onCancel">Cancel</button>
        <button
          v-if="currentStep < reviewIndex"
          class="btn role-primary"
          :disabled="!wizardSteps[currentStep + 1]?.ready"
          @click="nextStep"
        >
          Next
        </button>
        <button
          v-else
          class="btn role-primary"
          :disabled="submitting || !telemetryValid || (hasSharedQuestions && !sharedQuestionsValid) || !componentValuesValid || clusters.length === 0 || (missingCreds.length > 0 && props.mode === 'install')"
          @click="onInstall"
        >
          <i v-if="submitting" class="icon icon-spinner icon-spin mr-5" />
          {{ props.mode === 'install' ? 'Install' : 'Save' }}
        </button>
      </div>
    </div>

    <InstallProgressModal
      :show="showProgressModal"
      :progress="installProgress"
      :title="`Installing ${ blueprint?.spec.displayName || '' }`"
      @done="onProgressDone"
      @cancel="onProgressCancel"
      @retry-all="onProgressCancel"
      @retry-failed="onProgressCancel"
      @continue-anyway="onProgressDone"
    />
  </div>
</template>

<style scoped>
.custom-wizard {
  background: var(--body-bg, #fff); max-width: 100%; width: 100%;
  height: calc(100vh - 140px); display: flex; flex-direction: column; overflow: hidden;
}
.wizard-header { flex-shrink: 0; padding: 20px 24px 16px; }
.wizard-header h1 { margin: 0 0 4px; font-size: 20px; font-weight: 600; }
.wizard-nav { flex-shrink: 0; padding: 20px 24px; }
.steps-container {
  display: flex; justify-content: space-between; align-items: center; position: relative;
}
.steps-container::before {
  content: ''; position: absolute; top: 20px; left: 50px; right: 50px;
  height: 1px; background: var(--border); z-index: 0;
}
.step-item {
  display: flex; flex-direction: column; align-items: center;
  flex: 1; max-width: 200px; position: relative; z-index: 1;
}
.step-number {
  width: 40px; height: 40px; border-radius: 50%; border: 1px solid var(--border);
  display: flex; align-items: center; justify-content: center;
  background: var(--body-bg); color: var(--muted); font-size: 14px; margin-bottom: 8px;
}
.step-item.active .step-number { background: var(--primary); border-color: var(--primary); color: white; }
.step-item.completed .step-number { background: var(--success); border-color: var(--success); color: white; }
.step-label { font-size: 13px; color: var(--muted); text-align: center; }
.step-item.active .step-label { color: var(--primary); font-weight: 500; }
.wizard-content-wrapper { flex: 1; overflow-y: auto; }
.wizard-content { padding: 24px; }
.wizard-buttons-fixed {
  flex-shrink: 0; display: flex; align-items: center; gap: 12px; padding: 16px 24px;
}
.flex-spacer { flex: 1; }
.btn {
  display: inline-flex; align-items: center; gap: 6px; height: 36px; padding: 0 16px;
  font-size: 14px; font-weight: 500; border-radius: 4px; border: 1px solid; cursor: pointer;
}
.btn.role-primary { background: var(--primary); border-color: var(--primary); color: white; }
.btn.role-secondary { background: var(--body-bg); border-color: var(--border); color: var(--body-text); }
.btn:disabled { opacity: 0.6; cursor: not-allowed; }
.mb-20 { margin-bottom: 20px; }
.mr-10 { margin-right: 10px; }
.mr-5 { margin-right: 5px; }
.text-muted { color: var(--muted); font-size: 14px; }
.icon-spin { animation: spin 1s linear infinite; }
@keyframes spin { from { transform: rotate(0deg); } to { transform: rotate(360deg); } }
</style>

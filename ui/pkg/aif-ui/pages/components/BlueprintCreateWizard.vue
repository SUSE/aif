<script lang="ts" setup>
import { ref, computed, watch, getCurrentInstance, defineAsyncComponent } from 'vue';
import { useT } from '../../composables/useT';
import { provideKustomizeDrafts } from '../../composables/useKustomizeDrafts';
import { Banner } from '@components/Banner';
import BlueprintBasicInfoStep   from './wizard/BlueprintBasicInfoStep.vue';
import BlueprintAppSelectorStep from './wizard/BlueprintAppSelectorStep.vue';
// Steps 3 & 4 are loaded asynchronously so that Steps 1-2 render even before Task 4 files exist.
const BlueprintConfigStep       = defineAsyncComponent(() => import('./wizard/BlueprintConfigStep.vue'));
const BlueprintReviewCreateStep = defineAsyncComponent(() => import('./wizard/BlueprintReviewCreateStep.vue'));
import type { BlueprintBasicInfo, BlueprintSpec } from '../../types/blueprint-types';
import { SEMVER_PATTERN, DNS_LABEL_PATTERN, HELM_RELEASE_NAME_MAX } from '../../types/blueprint-types';
import { createBlueprint, buildBlueprintSpec } from '../../utils/blueprint-api';
import { operatorErrorMessage } from '../../utils/operator-config';
import { validateDependsOn } from '../../validators/blueprint';
import { validateComponentsValuesFrom, valuesFromErrorMessage } from '../../utils/values-from';
import { PRODUCT } from '../../config/suseai';

interface Props {
  editName?:    string;
  fromVersion?: string;
  prefill?:     BlueprintSpec;
}

const props  = defineProps<Props>();
const vm     = getCurrentInstance()!.proxy as any;
const router = vm.$router;
const route  = vm.$route;

const t = useT();
// Steps unmount on navigation; overlay drafts outlive them here.
provideKustomizeDrafts();
const cluster = (route?.params?.cluster as string) || '_';

const error      = ref<string | null>(null);
const submitting = ref(false);
const currentStep = ref(0);
const configurationValid = ref(false);
const configurationVisited = ref(false);
watch(currentStep, (step) => { if (step >= 2) configurationVisited.value = true; });

const basicInfo = ref<BlueprintBasicInfo>({
  displayName:   props.prefill?.displayName || '',
  version:       props.prefill?.version || '',
  description:   props.prefill?.description || '',
  allowRollback: props.prefill?.rollback !== 'Disabled',
});

const components = ref(
  props.prefill?.components?.map(c => ({ ...c })) || []
);

const namespacesValid = computed(() => components.value.every((c) => {
  const ns = c.targetNamespace?.trim();
  return !ns || (ns.length <= 63 && DNS_LABEL_PATTERN.test(ns));
}));

const releaseNamesValid = computed(() => components.value.every((c) => {
  const rn = c.releaseName?.trim();
  return !rn || (rn.length <= HELM_RELEASE_NAME_MAX && DNS_LABEL_PATTERN.test(rn));
}));

// Resolved (namespace, release name) pairs must be unique — a collision would
// fail at install. Empty targetNamespace shares the install-namespace bucket;
// empty releaseName falls back to the chart name.
const releaseNamesUnique = computed(() => {
  const seen = new Set<string>();
  for (const c of components.value) {
    const ns = c.targetNamespace?.trim() || '';
    const rn = c.releaseName?.trim() || c.chartName;
    // Null delimiter can never appear in a namespace or release name, so
    // distinct (ns, rn) pairs can never alias into the same bucket.
    const key = `${ ns }\u0000${ rn }`;
    if (seen.has(key)) return false;
    seen.add(key);
  }
  return true;
});

const componentsValid = computed(() =>
  components.value.length > 0 && namespacesValid.value && releaseNamesValid.value && releaseNamesUnique.value
);

// Deploy order and valuesFrom are edited on Configuration, so they gate only Review;
// derived from components so the result survives the step unmounting.
const configError = computed(() => {
  const valuesFromErr = validateComponentsValuesFrom(components.value);

  return validateDependsOn(components.value) ?? (valuesFromErr ? valuesFromErrorMessage(t, valuesFromErr) : null);
});

const wizardSteps = computed(() => [
  { label: t('suseai.wizard.steps.basicInfo', 'Basic Information'),      ready: true },
  {
    label: t('suseai.wizard.steps.selectApps', 'Select Applications'),
    ready: basicInfo.value.displayName.trim() !== '' && SEMVER_PATTERN.test(basicInfo.value.version),
  },
  { label: t('suseai.wizard.steps.configuration', 'Configuration'),   ready: componentsValid.value },
  { label: t('suseai.wizard.steps.review', 'Review'),                 ready: componentsValid.value && configError.value === null && configurationValid.value },
]);

function nextStep() {
  if (currentStep.value < 3 && wizardSteps.value[currentStep.value + 1]?.ready) currentStep.value++;
}

function previousStep() {
  if (currentStep.value > 0) currentStep.value--;
}

function goToStep(i: number) {
  if (i <= currentStep.value || wizardSteps.value[i].ready) currentStep.value = i;
}

function onCancel() {
  router.push({ name: `c-cluster-${ PRODUCT }-blueprints`, params: { cluster } });
}

async function onCreate() {
  if (!configurationValid.value) return;
  submitting.value = true;
  error.value = null;
  if (!namespacesValid.value) {
    error.value = t('suseai.wizard.form.componentNamespacesInvalid', 'One or more components have an invalid target namespace.');
    submitting.value = false;
    return;
  }
  if (!releaseNamesValid.value) {
    error.value = t('suseai.wizard.form.componentReleaseNamesInvalid', 'One or more components have an invalid release name.');
    submitting.value = false;
    return;
  }
  if (!releaseNamesUnique.value) {
    error.value = t('suseai.wizard.form.componentReleaseNamesDuplicate', 'Two or more components resolve to the same release name in the same namespace.');
    submitting.value = false;
    return;
  }
  if (configError.value) {
    error.value = configError.value;
    submitting.value = false;
    return;
  }
  try {
    const spec = buildBlueprintSpec(basicInfo.value, components.value, props.prefill);
    // In edit mode props.editName is the existing family (blueprint-name label);
    // pass it through so the new version stays grouped under the same tile.
    await createBlueprint(spec, props.editName);
    router.push({ name: `c-cluster-${ PRODUCT }-blueprints`, params: { cluster } });
  } catch (e: any) {
    error.value = operatorErrorMessage(e, t, 'Failed to create blueprint');
  } finally {
    submitting.value = false;
  }
}

const reviewForm = computed<BlueprintSpec>(() => buildBlueprintSpec(basicInfo.value, components.value, props.prefill));
</script>

<template>
  <div class="custom-wizard">
    <div class="wizard-header">
      <h1>{{ props.editName ? 'Edit Blueprint' : 'Create Blueprint' }}</h1>
      <p class="text-muted">{{ props.editName ? 'Save as a new version' : 'Define a reusable multi-app template' }}</p>
    </div>

    <div class="wizard-nav">
      <div class="steps-container">
        <div
          v-for="(step, idx) in wizardSteps"
          :key="step.label"
          class="step-item"
          :class="{ active: idx === currentStep, completed: idx < currentStep, disabled: !step.ready && idx > currentStep }"
          @click="goToStep(idx)"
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
        <BlueprintBasicInfoStep
          v-if="currentStep === 0"
          :form="basicInfo"
          :name-disabled="!!props.editName"
          @update:form="basicInfo = $event"
        />
        <BlueprintAppSelectorStep
          v-else-if="currentStep === 1"
          :components="components"
          @update:components="components = $event"
        />
        <BlueprintConfigStep
          v-if="configurationVisited"
          v-show="currentStep === 2"
          :key="components.map((component) => `${component.chartRepo}/${component.chartName}/${component.chartVersion}`).join('|')"
          :components="components"
          @update:components="components = $event"
          @update:valid="configurationValid = $event"
        />
        <BlueprintReviewCreateStep
          v-if="currentStep === 3"
          :form="reviewForm"
          :is-edit="!!props.editName"
        />
      </div>
    </div>

    <div class="wizard-buttons-fixed">
      <button v-if="currentStep > 0" class="btn role-secondary" @click="previousStep">Previous</button>
      <div class="flex-spacer" />
      <button class="btn role-secondary mr-10" @click="onCancel">Cancel</button>
      <button
        v-if="currentStep < 3"
        class="btn role-primary"
        :disabled="!wizardSteps[currentStep + 1]?.ready"
        @click="nextStep"
      >
        Next
      </button>
      <button
        v-else
        class="btn role-primary"
        :disabled="submitting || !wizardSteps[3].ready"
        @click="onCreate"
      >
        <i v-if="submitting" class="icon icon-spinner icon-spin mr-5" />
        {{ props.editName ? 'Save as New Version' : 'Create' }}
      </button>
    </div>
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
  cursor: pointer; flex: 1; max-width: 200px; position: relative; z-index: 1;
}
.step-number {
  width: 40px; height: 40px; border-radius: 50%; border: 1px solid var(--border);
  display: flex; align-items: center; justify-content: center;
  font-weight: 500; font-size: 14px; margin-bottom: 8px;
  background: var(--body-bg); color: var(--muted);
}
.step-item.active .step-number { background: var(--primary); border-color: var(--primary); color: white; }
.step-item.completed .step-number { background: var(--success); border-color: var(--success); color: white; }
.step-label { font-size: 13px; color: var(--muted); text-align: center; }
.step-item.active .step-label { color: var(--primary); font-weight: 500; }
.wizard-content-wrapper { flex: 1; overflow-y: auto; }
.wizard-content { padding: 24px; }
.wizard-buttons-fixed {
  flex-shrink: 0; display: flex; align-items: center; gap: 12px;
  padding: 16px 24px; background: var(--body-bg);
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

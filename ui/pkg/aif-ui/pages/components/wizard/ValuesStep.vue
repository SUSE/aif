<template>
  <div class="values-step">
    <div class="values-header">
      <h3>{{ t('suseai.wizard.form.valuesYaml', 'Configuration') }}</h3>
      <div class="header-actions">
        <div class="view-toggle" role="group" aria-label="Configuration view selector">
          <button
            type="button"
            class="btn btn-sm"
            :class="viewMode === 'form' ? 'role-primary' : 'role-secondary'"
            :disabled="!hasQuestions"
            @click="setViewMode('form')"
          >
            Form
          </button>
          <button
            type="button"
            class="btn btn-sm"
            :class="viewMode === 'yaml' ? 'role-primary' : 'role-secondary'"
            @click="setViewMode('yaml')"
          >
            YAML
          </button>
        </div>

        <Banner v-if="metadataError" color="error">
          {{ t(`suseai.wizard.questions.${metadataError}`, 'Invalid questions metadata.') }}
        </Banner>
        <Banner v-if="validationErrors.length || yamlError" color="error">
          <div v-if="yamlError">{{ t('suseai.wizard.questions.yamlInvalid', 'Values must be a valid YAML mapping. Fix the YAML before continuing.') }}</div>
          <div v-for="(error, idx) in validationErrors" :key="idx">{{ error }}</div>
        </Banner>

        <button
          class="btn btn-sm role-secondary"
          type="button"
          :disabled="loadingValues"
          @click="loadDefaults"
        >
          <i v-if="loadingValues" class="icon icon-spinner icon-spin" aria-hidden="true" />
          Load defaults
        </button>
      </div>
    </div>

    <div class="values-body" @input.capture="trackNumericInput">
      <div v-if="showFormView" class="form-container">
        <Loading v-if="questionsLoading" class="questions-loading" />
        <template v-else>
          <Tabbed
            v-if="questionsSource"
            ref="tabs"
            :side-tabs="true"
            :hide-single-tab="true"
            flat
            class="questions-tabs"
          >
            <Questions
              :key="defaultsGeneration"
              v-model:value="localValues"
              emit
              tabbed="multiple"
              :mode="normalizedMode"
              :in-store="inStoreValue"
              :target-namespace="targetNamespace"
              :source="rendererSource"
              :ignore-variables="ignoreVariables"
              @updated="handleQuestionsUpdated"
            />
          </Tabbed>
          <Banner v-else color="warning">
            {{ t('suseai.wizard.form.questionsUnavailable', 'Questions metadata is not available for this chart version. Use the YAML editor instead.') }}
          </Banner>
        </template>
      </div>

      <YamlEditor
        v-else
        :key="yamlGeneration"
        :value="yamlText"
        :as-object="false"
        class="values-editor"
        @update:value="handleYamlInput"
      />
    </div>

    <Banner v-if="versionDirty" color="info" class="mt-10">
      {{ t('suseai.wizard.form.versionDirtyWarning', 'Version changed after you edited values. Click "Load defaults from chart" to apply defaults for the new version, or continue with your customizations.') }}
    </Banner>
  </div>
</template>

<script lang="ts" setup>
import { computed, ref, watch, getCurrentInstance } from 'vue';
import { cloneDeep, isEqual, isPlainObject, set } from 'lodash';
import yaml from 'js-yaml';
import YamlEditor from '@shell/components/YamlEditor';
import { useT } from '../../../composables/useT';
import Questions from '@shell/components/Questions';
import Loading from '@shell/components/Loading';
import Tabbed from '@shell/components/Tabbed';
import { Banner } from '@components/Banner';
import { questionDocumentError, questionValueErrors, shownQuestions, withQuestionDefaults } from '../../../utils/blueprint-questions';

interface Props {
  values: Record<string, any>;
  chartRepo: string;
  chartName: string;
  chartVersion: string;
  loadingValues: boolean;
  versionDirty: boolean;
  hasQuestions: boolean;
  questionsSource: Record<string, any> | null;
  questionsLoading: boolean;
  ignoreVariables: string[];
  targetNamespace: string;
  mode: string;
  inStore: string | null;
  validateQuestions?: boolean;
  initializeDefaults?: boolean;
}

interface Emits {
  (e: 'update:values', values: Record<string, any>): void;
  (e: 'load-defaults', onLoaded: (values: Record<string, unknown>) => void): void;
  (e: 'values-edited'): void;
  (e: 'update:valid', valid: boolean): void;
}

const props = defineProps<Props>();
const emit = defineEmits<Emits>();

const t = useT();
const store = getCurrentInstance()!.proxy!.$store;

const viewMode = ref<'form' | 'yaml'>(props.hasQuestions ? 'form' : 'yaml');
const viewSelected = ref(false);
const yamlText = ref(yaml.dump(props.values));
let yamlSnapshot: Record<string, unknown> | undefined = cloneDeep(props.values);
const yamlError = ref(false);
const yamlGeneration = ref(0);
const defaultsGeneration = ref(0);
const invalidNumbers = ref(new Set<string>());
const metadataError = computed(() => questionDocumentError(props.questionsSource));
const safeSource = computed(() => metadataError.value ? null : props.questionsSource);
// The renderer annotates definitions with grouping/depth information.
const rendererSource = computed(() => cloneDeep(safeSource.value));
const validationErrors = computed(() => props.validateQuestions
  ? questionValueErrors(safeSource.value, props.values, store.getters, invalidNumbers.value) : []);
const valid = computed(() => !metadataError.value && !yamlError.value && validationErrors.value.length === 0);
watch(valid, (value) => emit('update:valid', value), { immediate: true });

watch(() => props.values, (value) => {
  if (invalidNumbers.value.size && safeSource.value) {
    const visible = new Set(shownQuestions(safeSource.value, value).map((question) => question.variable));
    invalidNumbers.value = new Set([...invalidNumbers.value].filter((variable) => visible.has(variable)));
  }
  if (!yamlError.value && !isEqual(yamlSnapshot, value)) {
    yamlText.value = yaml.dump(value);
    yamlSnapshot = cloneDeep(value);
    // The shell editor reads its value on mount, not on subsequent prop changes.
    yamlGeneration.value++;
  }
  if (props.validateQuestions || props.initializeDefaults) emit('update:values', value);
}, { deep: true });

let initializedQuestions: unknown;
watch(() => props.questionsSource, (source) => {
  if (!(props.validateQuestions || props.initializeDefaults) || !source || metadataError.value) return;
  if (isEqual(initializedQuestions, source.questions)) return;
  initializedQuestions = cloneDeep(source.questions);
  const values = withQuestionDefaults(source, props.values);
  if (!isEqual(values, props.values)) emit('update:values', values);
}, { immediate: true });
const normalizedMode = computed(() => props.mode === 'install' ? 'create' : 'edit');
const inStoreValue = computed(() => props.inStore || 'cluster');

const localValues = computed({
  get: () => props.values,
  set: (value: Record<string, any>) => {
    emit('update:values', value);
  }
});

const showFormView = computed(() => props.hasQuestions && !metadataError.value && viewMode.value === 'form');

watch(() => props.hasQuestions, (val) => {
  if (!val && viewMode.value === 'form') {
    viewMode.value = 'yaml';
  } else if (val && !viewSelected.value) {
    viewMode.value = 'form';
  }
});

function setViewMode(mode: 'form' | 'yaml') {
  if (yamlError.value && mode === 'form') return;
  if (invalidNumbers.value.size && mode === 'yaml') return;
  if (mode === 'form' && !props.hasQuestions) {
    return;
  }
  viewMode.value = mode;
  viewSelected.value = true;
}

function handleYamlInput(text: string) {
  yamlText.value = text;
  let value: unknown;
  try {
    value = yaml.load(text);
  } catch {
    // Parser messages can contain secret-valued YAML; show a generic error.
    yamlError.value = true;
    return;
  }
  yamlError.value = !isPlainObject(value);
  if (!yamlError.value) {
    yamlSnapshot = cloneDeep(value as Record<string, unknown>);
    emit('update:values', value as Record<string, unknown>);
    emit('values-edited');
  }
}

function handleQuestionsUpdated() {
  emit('update:values', props.values);
  emit('values-edited');
}

function trackNumericInput(event: Event) {
  if (!props.validateQuestions || !(event.target instanceof HTMLInputElement)) return;
  const row = event.target.closest('[data-testid^="int-row-"], [data-testid^="float-row-"]');
  const id = row?.getAttribute('data-testid');
  if (!id) return;
  const integer = id.startsWith('int-row-');
  const variable = id.slice(integer ? 'int-row-'.length : 'float-row-'.length);
  if (event.target.value.trim() === '') {
    invalidNumbers.value = new Set([...invalidNumbers.value].filter((path) => path !== variable));
    const values = cloneDeep(props.values);
    // Keep an explicit empty answer so defaults cannot restore the old number.
    set(values, variable, null);
    emit('update:values', values);
    emit('values-edited');
    return;
  }
  const value = Number(event.target.value);
  const parsed = integer ? Number.parseInt(event.target.value, 10) : Number.parseFloat(event.target.value);
  const validNumber = event.target.value.trim() !== '' && Number.isFinite(value) && parsed === value && (!integer || Number.isInteger(value));
  // Rancher's numeric inputs suppress invalid edits instead of emitting them.
  // Track that draft state so a stale valid model cannot pass wizard validation.
  const next = new Set(invalidNumbers.value);
  if (validNumber) next.delete(variable);
  else next.add(variable);
  invalidNumbers.value = next;
}

function loadDefaults() {
  // Only a successful replacement may discard invalid editor drafts.
  emit('load-defaults', (values) => {
    yamlError.value = false;
    invalidNumbers.value = new Set();
    yamlText.value = yaml.dump(values);
    yamlSnapshot = cloneDeep(values);
    yamlGeneration.value++;
    defaultsGeneration.value++;
  });
}
</script>

<style scoped>
.values-step {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.values-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 16px;
}

.values-header h3 {
  margin: 0;
  font-size: 18px;
  font-weight: 600;
  color: var(--body-text);
}

.header-actions {
  display: flex;
  align-items: center;
  gap: 10px;
}

.view-toggle {
  display: inline-flex;
  border: 1px solid var(--border);
  border-radius: 6px;
  overflow: hidden;
}

.view-toggle .btn {
  border-radius: 0;
}

.values-body {
  min-height: 400px;
}

.values-editor {
  min-height: 400px;
}

.form-container {
  min-height: 400px;
  padding: 0 4px;
  background: transparent;
}

.questions-loading {
  min-height: 200px;
}

.questions-tabs :deep(.tabbed-container.side-tabs) {
  box-shadow: none;
  border-radius: 0;
  background: transparent;
}

.questions-tabs :deep(.tabbed-container.side-tabs .tabs) {
  border: none;
  background: transparent;
}

.questions-tabs :deep(.tabbed-container.side-tabs .tab-container) {
  background: transparent;
  border: none;
  box-shadow: none;
  padding: 0;
}

.mt-10 {
  margin-top: 10px;
}
</style>

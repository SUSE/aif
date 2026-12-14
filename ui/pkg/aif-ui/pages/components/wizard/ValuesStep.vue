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

    <div class="values-body">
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
              v-model:value="draft"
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
import { computed, ref, watch, getCurrentInstance, onBeforeUnmount } from 'vue';
import { cloneDeep, isEqual, isPlainObject } from 'lodash';
import yaml from 'js-yaml';
import YamlEditor from '@shell/components/YamlEditor';
import { useT } from '../../../composables/useT';
import Questions from '@shell/components/Questions';
import Loading from '@shell/components/Loading';
import Tabbed from '@shell/components/Tabbed';
import { Banner } from '@components/Banner';
import { questionDocumentError, questionValueErrors, withQuestionDefaults } from '../../../utils/blueprint-questions';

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
const metadataError = computed(() => questionDocumentError(props.questionsSource));
const safeSource = computed(() => metadataError.value ? null : props.questionsSource);
// The renderer annotates definitions with grouping/depth information.
const rendererSource = computed(() => cloneDeep(safeSource.value));
// Rancher's Questions edits its value in place, so it gets a private copy;
// changes leave as fresh objects and the parent's state is never mutated.
const draft = ref<Record<string, any>>(cloneDeep(props.values));
let lastEmitted: Record<string, any> = cloneDeep(props.values);

function emitDraft() {
  if (isEqual(draft.value, lastEmitted)) return;
  lastEmitted = cloneDeep(draft.value);
  emit('update:values', cloneDeep(draft.value));
}

watch(() => props.values, (value) => {
  lastEmitted = cloneDeep(value);
  if (!isEqual(value, draft.value)) draft.value = cloneDeep(value);
}, { deep: true });

watch(draft, (value) => {
  if (!yamlError.value && !isEqual(yamlSnapshot, value)) {
    yamlText.value = yaml.dump(value);
    yamlSnapshot = cloneDeep(value);
    // The shell editor reads its value on mount, not on subsequent prop changes.
    yamlGeneration.value++;
  }
  emitDraft();
}, { deep: true });

const validationErrors = computed(() => props.validateQuestions
  ? questionValueErrors(safeSource.value, draft.value, store.getters) : []);
const valid = computed(() => !metadataError.value && !yamlError.value && validationErrors.value.length === 0);
watch(valid, (value) => emit('update:valid', value), { immediate: true });
// An unmounted editor holds no draft, so it no longer blocks; the parent keeps
// the last values that parsed.
onBeforeUnmount(() => emit('update:valid', true));

let initializedQuestions: unknown;
watch(() => props.questionsSource, (source) => {
  if (!props.initializeDefaults || !source || metadataError.value) return;
  if (isEqual(initializedQuestions, source.questions)) return;
  initializedQuestions = cloneDeep(source.questions);
  draft.value = withQuestionDefaults(source, draft.value);
}, { immediate: true });
const normalizedMode = computed(() => props.mode === 'install' ? 'create' : 'edit');
const inStoreValue = computed(() => props.inStore || 'cluster');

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
    draft.value = cloneDeep(value as Record<string, unknown>);
    emitDraft();
    emit('values-edited');
  }
}

function handleQuestionsUpdated() {
  emitDraft();
  emit('values-edited');
}

function loadDefaults() {
  // Only a successful replacement may discard invalid editor drafts.
  emit('load-defaults', (values) => {
    yamlError.value = false;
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

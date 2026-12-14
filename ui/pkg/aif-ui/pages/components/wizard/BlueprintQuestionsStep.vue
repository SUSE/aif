<template>
  <div class="step-content">
    <p class="text-muted mb-20">
      {{ t('suseai.wizard.sections.blueprintQuestionsDesc', 'Configure the blueprint from one form. You can refine individual components in the next step.') }}
    </p>
    <Banner v-if="metadataError" color="error">
      {{ t(`suseai.wizard.questions.${metadataError}`, 'Invalid blueprint questions metadata.') }}
    </Banner>
    <ValuesStep
      v-else
      :values="editedValues"
      chart-repo=""
      chart-name=""
      chart-version=""
      :loading-values="false"
      :version-dirty="false"
      :has-questions="true"
      :questions-source="source"
      :questions-loading="false"
      :ignore-variables="[]"
      :target-namespace="targetNamespace"
      :mode="mode"
      in-store="cluster"
      validate-questions
      @update:values="onValuesUpdate"
      @update:valid="emit('update:valid', $event)"
      @load-defaults="loadDefaults"
    />
  </div>
</template>

<script lang="ts" setup>
import { computed, ref, watch } from 'vue';
import { cloneDeep, get, has, isEqual, set, unset } from 'lodash';
import { Banner } from '@components/Banner';
import { useT } from '../../../composables/useT';
import ValuesStep from './ValuesStep.vue';
import { sharedQuestionSource, sharedQuestionsError, withQuestionDefaults } from '../../../utils/blueprint-questions';
import {
  diffComponentOverrides, resolveInitialFormState, seedComponentValues, seedComponentEnabled, seedComponentDependsOn,
} from '../../../utils/blueprint-customize';
import type { BlueprintComponent, BlueprintQuestions, BlueprintQuestion } from '../../../types/blueprint-types';
import type { ComponentValueOverride } from '../../../types/aiworkload-types';

const props = defineProps<{
  questions: BlueprintQuestions;
  components: BlueprintComponent[];
  existingValues: ComponentValueOverride[];
  modelValue: ComponentValueOverride[];
  targetNamespace: string;
  mode: 'install' | 'manage';
}>();
const emit = defineEmits<{
  (e: 'update:modelValue', value: ComponentValueOverride[]): void;
  (e: 'update:valid', valid: boolean): void;
}>();
const t = useT();
const metadataError = computed(() => sharedQuestionsError(props.questions, props.components));
const source = computed(() => sharedQuestionSource(props.questions, props.components));
const editedValues = ref(cloneDeep(seedComponentValues(props.components, props.modelValue)));

watch(metadataError, (error) => { if (error) emit('update:valid', false); }, { immediate: true });

function eachQuestion(questions: BlueprintQuestion[], visit: (question: BlueprintQuestion) => void) {
  for (const question of questions) {
    visit(question);
    if (question.subquestions) eachQuestion(question.subquestions, visit);
  }
}

function onValuesUpdate(values: Record<string, Record<string, unknown>>) {
  if (metadataError.value) return;
  const state = resolveInitialFormState(props.components, props.existingValues, props.modelValue);
  state.values = cloneDeep(state.values);
  const defaults = seedComponentValues(props.components);
  eachQuestion(props.questions.questions, (question) => {
    const qualified = `${question.component}.${question.variable}`;
    const componentValues = state.values[question.component!];
    if (has(values, qualified)) {
      set(componentValues, question.variable, cloneDeep(get(values, qualified)));
    } else if (has(defaults[question.component!], question.variable)) {
      set(componentValues, question.variable, cloneDeep(get(defaults[question.component!], question.variable)));
    } else {
      unset(componentValues, question.variable);
    }
  });
  const overrides = diffComponentOverrides(
    defaults, state.values,
    seedComponentEnabled(props.components), state.enabled,
    { blueprintDependsOn: seedComponentDependsOn(props.components), editedDependsOn: state.dependsOn, editedKustomize: state.kustomize },
  );
  if (!isEqual(state.values, editedValues.value)) editedValues.value = state.values;
  if (!isEqual(overrides, props.modelValue)) emit('update:modelValue', overrides);
}

// Apply question defaults for unanswered questions when the step opens.
if (!metadataError.value) {
  const initial = withQuestionDefaults(source.value, editedValues.value);
  if (!isEqual(initial, editedValues.value)) onValuesUpdate(initial as Record<string, Record<string, unknown>>);
}

function loadDefaults(onLoaded: (values: Record<string, unknown>) => void) {
  const values = withQuestionDefaults(source.value, seedComponentValues(props.components));
  onValuesUpdate(values);
  onLoaded(values);
}
</script>

import { cloneDeep, get, isEqual, isPlainObject, set, toPath } from 'lodash';
import Questions from '@shell/components/Questions';
import Question from '@shell/components/Questions/Question';
import { validateLength } from '@shell/utils/validators';
import type { BlueprintComponent, BlueprintQuestion, BlueprintQuestions } from '../types/blueprint-types';
import { isBuiltinChartRepo } from './blueprint-customize';

export interface QuestionSource {
  questions?: BlueprintQuestions;
  values?: Record<string, unknown>;
  chart?: { name: string };
  [key: string]: unknown;
}

export function componentQuestionSource(component: BlueprintComponent, chart?: QuestionSource): QuestionSource | null {
  if (component.questions !== undefined) {
    return cloneDeep({ questions: component.questions, values: component.values || {}, chart: { name: component.chartName } });
  }
  return chart ? cloneDeep({ ...chart, values: component.values || {} }) : null;
}

export function sharedQuestionsError(questions: BlueprintQuestions | undefined, components: BlueprintComponent[]): string | undefined {
  if (!questions) return undefined;
  const documentError = questionDocumentError({ questions });
  if (documentError) return documentError;
  // Built-in chart components take no Helm values, so they can't be targeted.
  const names = new Set(components.filter((component) => !isBuiltinChartRepo(component.chartRepo)).map((component) => component.chartName));
  const check = (entries: BlueprintQuestion[]): boolean => entries.every((question) =>
    typeof question.component === 'string' && names.has(question.component) &&
    // Qualified variables are lodash paths, so the component must be a single path segment.
    isEqual(toPath(question.component), [question.component]) &&
    !['__proto__', 'prototype', 'constructor'].includes(question.component) &&
    (question.subquestions === undefined || check(question.subquestions)));
  return check(questions.questions) ? undefined : 'questionsTargets';
}

export function sharedQuestionSource(questions: BlueprintQuestions, components: BlueprintComponent[]): QuestionSource | null {
  if (sharedQuestionsError(questions, components)) return null;
  const qualify = (entries: BlueprintQuestion[]): BlueprintQuestion[] => entries.map((question) => ({
    ...cloneDeep(question),
    variable:     `${question.component}.${question.variable}`,
    subquestions: question.subquestions && qualify(question.subquestions),
  }));
  return {
    questions: { ...cloneDeep(questions), questions: qualify(questions.questions) },
    values:    Object.fromEntries(components.map((component) => [component.chartName, cloneDeep(component.values || {})])),
  };
}

export function questionDocumentError(source: QuestionSource | null): string | undefined {
  if (!source?.questions) return undefined;
  if (!Array.isArray(source.questions.questions)) return 'questionsArray';
  const check = (questions: BlueprintQuestion[]): boolean => questions.every((question) => {
    if (!isPlainObject(question) || typeof question.variable !== 'string' || !question.variable.trim()) return false;
    if (question.type !== undefined && typeof question.type !== 'string') return false;
    if (['enum', 'radio'].includes(question.type?.toLowerCase() || '') &&
        !Array.isArray(question.options) && !isPlainObject(question.options)) return false;
    if (toPath(question.variable).some((part) => ['__proto__', 'prototype', 'constructor'].includes(part))) return false;
    return question.subquestions === undefined || (Array.isArray(question.subquestions) && check(question.subquestions));
  });
  return check(source.questions.questions) ? undefined : 'questionsVariables';
}

// The functions below borrow Rancher's Questions internals so the wizard
// matches what the renderer shows. Contract tests pin that behavior; if a shell
// upgrade changes the internals, these return null and callers fail closed.

export function shownQuestions(source: QuestionSource, values: Record<string, unknown>): BlueprintQuestion[] | null {
  // Use Rancher's own conditional/subquestion evaluator, including legacy show_if.
  const context = {
    ...Questions.methods,
    value: values,
    allQuestions: cloneDeep(source.questions?.questions || []),
    ignoreVariables: [],
    valueGeneration: 0,
  };
  try {
    const shown = Questions.computed.shownQuestions.call(context);
    return Array.isArray(shown) ? shown : null;
  } catch {
    return null;
  }
}

function questionRuleErrors(question: BlueprintQuestion, label: string, value: unknown, getters: Record<string, unknown>): string[] | null {
  try {
    const rules = Question.computed.rules.call({ question, displayLabel: label, $store: { getters } });
    if (!Array.isArray(rules)) return null;
    return rules.flatMap((rule: (value: unknown) => string[]) => rule(value));
  } catch {
    return null;
  }
}

export function withQuestionDefaults(source: QuestionSource | null, values: Record<string, unknown>): Record<string, unknown> {
  const result = cloneDeep(values);
  if (!source?.questions || questionDocumentError(source)) return result;
  // A default can reveal another question; iterate to a fixed point.
  for (;;) {
    const before = cloneDeep(result);
    const shown = shownQuestions(source, result);
    if (!shown) return result;
    for (const question of shown) {
      if (get(result, question.variable) !== undefined || question.default === undefined) continue;
      const value = question.type === 'boolean' && typeof question.default === 'string'
        ? question.default === 'true' : cloneDeep(question.default);
      set(result, question.variable, value);
    }
    if (isEqual(before, result)) return result;
  }
}

export function questionValueErrors(
  source: QuestionSource | null,
  values: Record<string, unknown>,
  getters: { 'i18n/t': (key: string, args?: Record<string, unknown>) => string; [key: string]: unknown },
): string[] {
  if (!source?.questions || questionDocumentError(source)) return [];
  const shown = shownQuestions(source, values);
  if (!shown) return [getters['i18n/t']('suseai.wizard.questions.evaluationFailed')];
  const errors: string[] = [];
  for (const question of shown) {
    const value = get(values, question.variable);
    const label = String(question.label || question.variable);
    const empty = value === undefined || value === null || value === '' || (Array.isArray(value) && !value.length);
    if (question.required && empty) {
      errors.push(getters['i18n/t']('suseai.wizard.questions.required', { label }));
    }
    if (empty) continue;
    const type = question.type?.toLowerCase();
    const options = Array.isArray(question.options)
      ? question.options.map((option) => isPlainObject(option) ? option.value : option)
      : question.options && typeof question.options === 'object' ? Object.keys(question.options) : undefined;
    const answers = question.multiple && Array.isArray(value) ? value : [value];
    if ((type === 'int' && !Number.isInteger(value)) || (type === 'float' && (typeof value !== 'number' || !Number.isFinite(value))) ||
        (type === 'boolean' && typeof value !== 'boolean') ||
        ((type === 'enum' || type === 'radio') && options && !answers.every((answer) => options.includes(answer)))) {
      errors.push(getters['i18n/t']('suseai.wizard.questions.invalid', { label }));
    }
    const ruleErrors = questionRuleErrors(question, label, value, getters);
    if (!ruleErrors) return [getters['i18n/t']('suseai.wizard.questions.evaluationFailed')];
    errors.push(...ruleErrors);
    if (typeof question.max_length === 'number') {
      errors.push(...validateLength(value, { maxLength: question.max_length, type: type || '' }, label, getters));
    }
  }
  return errors;
}

type QuestionGetters = { 'i18n/t': (key: string, args?: Record<string, unknown>) => string; [key: string]: unknown };

// componentQuestionErrors validates a component's values against the questions
// embedded in its Blueprint entry. Chart-provided questions are not enforced:
// their answers may come from the chart's own values.yaml, which isn't loaded here.
export function componentQuestionErrors(component: BlueprintComponent, values: Record<string, unknown>, getters: QuestionGetters): string[] {
  // A built-in chart component has no values editor; the API rejects its questions.
  if (component.questions === undefined || isBuiltinChartRepo(component.chartRepo)) return [];
  const source = componentQuestionSource(component);
  const documentError = questionDocumentError(source);
  if (documentError) return [getters['i18n/t'](`suseai.wizard.questions.${ documentError }`)];
  return questionValueErrors(source, values, getters);
}

// sharedQuestionErrors validates the Blueprint's shared setup answers;
// values holds each component's effective values, keyed by chartName.
export function sharedQuestionErrors(
  questions: BlueprintQuestions,
  components: BlueprintComponent[],
  values: Record<string, Record<string, unknown>>,
  getters: QuestionGetters,
): string[] {
  const error = sharedQuestionsError(questions, components);
  if (error) return [getters['i18n/t'](`suseai.wizard.questions.${ error }`)];
  return questionValueErrors(sharedQuestionSource(questions, components), values, getters);
}

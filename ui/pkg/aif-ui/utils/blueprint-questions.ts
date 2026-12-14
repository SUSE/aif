import { cloneDeep, get, isEqual, isPlainObject, set, toPath } from 'lodash';
import Questions from '@shell/components/Questions';
import Question from '@shell/components/Questions/Question';
import { validateLength } from '@shell/utils/validators';
import type { BlueprintComponent, BlueprintQuestion, BlueprintQuestions } from '../types/blueprint-types';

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
  const names = new Set(components.map((component) => component.chartName));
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

export function shownQuestions(source: QuestionSource, values: Record<string, unknown>): BlueprintQuestion[] {
  // Use Rancher's own conditional/subquestion evaluator, including legacy show_if.
  const context = {
    ...Questions.methods,
    value: values,
    allQuestions: cloneDeep(source.questions?.questions || []),
    ignoreVariables: [],
    valueGeneration: 0,
  };
  return Questions.computed.shownQuestions.call(context);
}

export function withQuestionDefaults(source: QuestionSource | null, values: Record<string, unknown>): Record<string, unknown> {
  const result = cloneDeep(values);
  if (!source?.questions || questionDocumentError(source)) return result;
  // A default can reveal another question; iterate to a fixed point.
  for (;;) {
    const before = cloneDeep(result);
    for (const question of shownQuestions(source, result)) {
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
  invalidNumbers: ReadonlySet<string> = new Set(),
): string[] {
  if (!source?.questions || questionDocumentError(source)) return [];
  const errors: string[] = [];
  for (const question of shownQuestions(source, values)) {
    const value = get(values, question.variable);
    const label = String(question.label || question.variable);
    if (invalidNumbers.has(question.variable)) {
      errors.push(getters['i18n/t']('suseai.wizard.questions.invalid', { label }));
      continue;
    }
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
    const rules = Question.computed.rules.call({ question, displayLabel: label, $store: { getters } });
    for (const rule of rules) errors.push(...rule(value));
    if (typeof question.max_length === 'number') {
      errors.push(...validateLength(value, { maxLength: question.max_length, type: type || '' }, label, getters));
    }
  }
  return errors;
}

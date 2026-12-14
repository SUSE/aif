import { describe, expect, it } from 'vitest';
import { componentQuestionSource, questionDocumentError, questionValueErrors, sharedQuestionSource, sharedQuestionsError, withQuestionDefaults } from '../blueprint-questions';
import type { BlueprintComponent } from '../../types/blueprint-types';

const component: BlueprintComponent = {
  chartRepo: 'repo', chartName: 'app', chartVersion: '1.0.0', values: { enabled: false },
  questions: { questions: [{ variable: 'enabled', type: 'boolean', default: true, custom: { keep: [1] } }] },
};

describe('Blueprint question metadata and defaults', () => {
  it('qualifies shared questions across components and rejects invalid targets', () => {
    const components = [component, { chartRepo: 'repo', chartName: 'frontend', chartVersion: '1.0.0' }];
    const questions = { questions: [
      { component: 'app', variable: 'enabled', type: 'boolean', default: true, show_subquestion_if: true,
        subquestions: [{ component: 'frontend', variable: 'replicas', type: 'int', default: 2 }] },
    ] };
    const source = sharedQuestionSource(questions, components)!;
    expect(source.questions?.questions[0].variable).toBe('app.enabled');
    expect(source.questions?.questions[0].subquestions?.[0].variable).toBe('frontend.replicas');
    expect(withQuestionDefaults(source, { app: {}, frontend: {} })).toEqual({ app: { enabled: true }, frontend: { replicas: 2 } });
    expect(questions.questions[0].variable).toBe('enabled');
    expect(sharedQuestionsError({ questions: [{ component: 'missing', variable: 'enabled' }] }, components)).toBe('questionsTargets');
    const dotted = [{ chartRepo: 'repo', chartName: 'my.chart', chartVersion: '1.0.0' }];
    expect(sharedQuestionsError({ questions: [{ component: 'my.chart', variable: 'enabled' }] }, dotted)).toBe('questionsTargets');
    expect(sharedQuestionsError({ questions: [{ component: 'app', variable: '__proto__.polluted' }] }, components)).toBe('questionsVariables');
  });
  it('clones document metadata and uses Blueprint defaults for conditional resets', () => {
    const source = componentQuestionSource(component, { questions: { questions: [{ variable: 'upstream' }] } })!;
    expect(source.questions).toEqual(component.questions);
    expect(source.values).toEqual({ enabled: false });
    source.questions!.questions[0].custom = 'changed';
    expect(component.questions!.questions[0].custom).toEqual({ keep: [1] });
  });

  it('does not replace explicit false, zero, empty strings, or null with defaults', () => {
    const source = { questions: { questions: ['boolean', 'int', 'string', 'string'].map((type, index) => ({
      variable: `value${index}`, type, default: 'replacement',
    })) } };
    const values = { value0: false, value1: 0, value2: '', value3: null };
    expect(withQuestionDefaults(source, values)).toEqual(values);
  });

  it('initializes newly revealed subquestions using Rancher conditional semantics', () => {
    const source = { questions: { questions: [{
      variable: 'enabled', type: 'boolean', default: 'true', show_subquestion_if: true,
      subquestions: [{ variable: 'replicas', type: 'int', default: 2 }],
    }] } };
    expect(withQuestionDefaults(source, {})).toEqual({ enabled: true, replicas: 2 });
  });

  it('rejects unsafe variable paths before invoking the renderer', () => {
    const source = { questions: { questions: [{ variable: '__proto__.polluted', default: true }] } };
    expect(questionDocumentError(source)).toBe('questionsVariables');
    expect(withQuestionDefaults(source, {})).toEqual({});
  });

  it('validates values without leaking answer contents in custom errors', () => {
    const source = { questions: { questions: [{ variable: 'count', type: 'int', required: true }] } };
    const getters = { 'i18n/t': (key: string) => key };
    expect(questionValueErrors(source, { count: 'not-an-int' }, getters)).toEqual(['suseai.wizard.questions.invalid']);
    expect(questionValueErrors(source, {}, getters)).toEqual(['suseai.wizard.questions.required']);
  });

  it('accepts Rancher enum option objects, option maps, and multiple selections', () => {
    const getters = { 'i18n/t': (key: string) => key };
    for (const options of [['a', 'b'], [{ label: 'A', value: 'a' }, { label: 'B', value: 'b' }], { a: 'A', b: 'B' }]) {
      const source = { questions: { questions: [{ variable: 'choice', type: 'enum', multiple: true, options }] } };
      expect(questionValueErrors(source, { choice: ['a', 'b'] }, getters)).toEqual([]);
      expect(questionValueErrors(source, { choice: ['unknown'] }, getters)).toEqual(['suseai.wizard.questions.invalid']);
    }
  });

  it('enforces maximum answer lengths using the shell validator', () => {
    const source = { questions: { questions: [{ variable: 'name', type: 'string', max_length: 3 }] } };
    const getters = { 'i18n/t': (key: string) => key };
    expect(questionValueErrors(source, { name: 'long' }, getters)).toEqual(['validation.stringLength.max']);
  });
});

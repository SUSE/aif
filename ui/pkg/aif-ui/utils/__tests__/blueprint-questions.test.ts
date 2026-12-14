import { afterEach, describe, expect, it, vi } from 'vitest';
import Questions from '@shell/components/Questions';
import Question from '@shell/components/Questions/Question';
import { componentQuestionErrors, componentQuestionSource, questionDocumentError, questionValueErrors, sharedQuestionSource, sharedQuestionsError, shownQuestions, withQuestionDefaults } from '../blueprint-questions';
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
    const builtin = [{ chartRepo: 'aif-builtin', chartName: 'aif-overlay', chartVersion: '1.0.0' }];
    expect(sharedQuestionsError({ questions: [{ component: 'aif-overlay', variable: 'x' }] }, builtin)).toBe('questionsTargets');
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

// These run against the real, unmocked Rancher shell. They pin the internals
// blueprint-questions borrows, so a shell upgrade that changes them fails here.
describe('Rancher Questions contract', () => {
  const getters = { 'i18n/t': (key: string) => key };
  const shown = (questions: Record<string, unknown>[], values: Record<string, unknown>) => shownQuestions(
    { questions: { questions: questions as { variable: string }[] } }, values,
  )?.map((question) => question.variable);

  it('evaluates show_if with && and != over nested values', () => {
    const questions = [
      { variable: 'a.enabled', type: 'boolean' },
      { variable: 'a.mode', type: 'string' },
      { variable: 'both', show_if: 'a.enabled=true&&a.mode=fast' },
      { variable: 'notSlow', show_if: 'a.mode!=slow' },
    ];
    expect(shown(questions, { a: { enabled: true, mode: 'fast' } })).toEqual(['a.enabled', 'a.mode', 'both', 'notSlow']);
    expect(shown(questions, { a: { enabled: false, mode: 'slow' } })).toEqual(['a.enabled', 'a.mode']);
  });

  it('evaluates legacy show_if values containing hyphens', () => {
    const questions = [{ variable: 'storage' }, { variable: 'size', show_if: 'storage=local-path' }];
    expect(shown(questions, { storage: 'local-path' })).toEqual(['storage', 'size']);
    expect(shown(questions, { storage: 'nfs' })).toEqual(['storage']);
  });

  it('shows nested subquestions only when show_subquestion_if matches', () => {
    const questions = [{
      variable: 'gpu.enabled', type: 'boolean', show_subquestion_if: true,
      subquestions: [{ variable: 'gpu.count', subquestions: undefined }],
    }];
    expect(shown(questions, { gpu: { enabled: true } })).toEqual(['gpu.enabled', 'gpu.count']);
    expect(shown(questions, { gpu: { enabled: false } })).toEqual(['gpu.enabled']);
  });

  it('reports min, max, valid_chars, and hostname rule errors', () => {
    const errors = (question: Record<string, unknown>, value: unknown) => questionValueErrors(
      { questions: { questions: [{ variable: 'v', ...question }] } }, { v: value }, getters,
    );
    expect(errors({ type: 'int', min: 2 }, 1)).toEqual(['validation.number.min']);
    expect(errors({ type: 'int', max: 2 }, 3)).toEqual(['validation.number.max']);
    expect(errors({ type: 'string', valid_chars: 'a-z' }, 'ABC')).toEqual(['validation.chars']);
    expect(errors({ type: 'hostname' }, 'not a host')).not.toEqual([]);
    expect(errors({ type: 'int', min: 2, max: 5 }, 3)).toEqual([]);
  });

  it('still ignores max_length in the shell rules, so it is validated separately', () => {
    // Rancher passes it as maxLenght; if that is fixed upstream this reports the error twice.
    expect(questionValueErrors({ questions: { questions: [{ variable: 'v', type: 'string', max_length: 3 }] } }, { v: 'long' }, getters))
      .toEqual(['validation.stringLength.max']);
  });
});

describe('Rancher Questions adapter failures', () => {
  afterEach(() => vi.restoreAllMocks());
  const source = { questions: { questions: [{ variable: 'v', type: 'string', required: true, default: 'x' }] } };
  const getters = { 'i18n/t': (key: string) => key };

  it('fails closed when the conditional evaluator throws or changes shape', () => {
    for (const impl of [() => { throw new Error('changed'); }, () => undefined]) {
      vi.spyOn(Questions.computed, 'shownQuestions').mockImplementation(impl as () => never);
      expect(questionValueErrors(source, { v: 'set' }, getters)).toEqual(['suseai.wizard.questions.evaluationFailed']);
      expect(withQuestionDefaults(source, {})).toEqual({});
      vi.restoreAllMocks();
    }
  });

  it('fails closed when the shell rules throw', () => {
    vi.spyOn(Question.computed, 'rules').mockImplementation(() => { throw new Error('changed'); });
    expect(questionValueErrors(source, { v: 'set' }, getters)).toEqual(['suseai.wizard.questions.evaluationFailed']);
  });
});

describe('componentQuestionErrors', () => {
  const getters = { 'i18n/t': (key: string) => key };

  it('ignores questions on a built-in chart component, which has no values editor', () => {
    const builtin: BlueprintComponent = {
      chartRepo: 'aif-builtin', chartName: 'aif-overlay', chartVersion: '1.0.0',
      questions: { questions: [{ variable: 'required', type: 'string', required: true }] },
    };
    expect(componentQuestionErrors(builtin, {}, getters)).toEqual([]);
    expect(componentQuestionErrors({ ...builtin, chartRepo: 'repo' }, {}, getters)).toEqual(['suseai.wizard.questions.required']);
  });
});

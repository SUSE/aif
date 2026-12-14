// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest';
import { flushPromises, mount } from '@vue/test-utils';
import type { ComponentCustomProperties } from 'vue';
import yaml from 'js-yaml';
import BlueprintCustomizeStep from '../BlueprintCustomizeStep.vue';
import BlueprintConfigStep from '../BlueprintConfigStep.vue';
import BlueprintQuestionsStep from '../BlueprintQuestionsStep.vue';
import ValuesStep from '../ValuesStep.vue';
import { fetchChartDefaultValues } from '../../../../services/rancher-apps';
import type { BlueprintComponent } from '../../../../types/blueprint-types';
import type { ComponentValueOverride } from '../../../../types/aiworkload-types';

vi.mock('@components/Form/LabeledInput', () => ({
  LabeledInput: {
    props: ['value', 'label', 'type'],
    emits: ['update:value'],
    template: '<div><label>{{ label }}<input :type="type === \'password\' ? \'password\' : \'text\'" :value="value" @input="$emit(\'update:value\', $event.target.value)" /></label></div>',
  },
}));
vi.mock('@components/Form/Checkbox', () => ({
  Checkbox: {
    props: ['value', 'label'],
    emits: ['update:value'],
    template: '<label><input type="checkbox" :checked="value" @change="$emit(\'update:value\', $event.target.checked)" />{{ label }}</label>',
  },
}));
vi.mock('@shell/components/YamlEditor', () => ({
  default: {
    props: ['value'],
    emits: ['update:value'],
    template: '<textarea :value="value" @input="$emit(\'update:value\', $event.target.value)" />',
  },
}));
vi.mock('@shell/components/Tabbed', () => ({ default: { template: '<div><slot /></div>' } }));
vi.mock('@shell/components/Tabbed/Tab', () => ({ default: { template: '<div><slot /></div>' } }));
vi.mock('../../../../services/rancher-apps', async (original) => ({
  ...await original<typeof import('../../../../services/rancher-apps')>(),
  listGitClusterRepoNames: vi.fn(async () => []),
  fetchChartDefaultValues: vi.fn(),
}));
const component: BlueprintComponent = {
  chartRepo: 'repo', chartName: 'ollama', chartVersion: '1.0.0',
  values: { untouched: { array: [1, 2] }, ingress: { host: 'initial.example.com' } },
  questions: { questions: [
    { variable: 'ingress.host', type: 'string', required: true, group: 'Network' },
    { variable: 'gpu.enabled', type: 'boolean', default: false, group: 'GPU' },
    { variable: 'gpu.count', type: 'int', required: true, default: 1, min: 1, show_if: 'gpu.enabled=true', group: 'GPU' },
    { variable: 'token', type: 'password', group: 'Network' },
  ] },
};
const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => wrappers.splice(0).forEach((wrapper) => wrapper.unmount()));

function mountGlobal(dispatch = vi.fn()) {
  const translate = (key: string, args?: Record<string, unknown>) => `${key}${args ? JSON.stringify(args) : ''}`;
  const store = {
    getters: {
      'i18n/t': translate,
      'i18n/exists': () => false,
      'i18n/withFallback': (_key: string, _unused: unknown, fallback: string) => fallback,
    },
    dispatch,
  };
  return {
    provide: { store },
    mocks: { t: translate, $fetchState: { pending: false } },
    config: { globalProperties: { $store: store } as unknown as ComponentCustomProperties },
    stubs: {
      Banner: { template: '<div><slot /></div>' },
      Tabbed: { template: '<div><slot /></div>' },
      Tab: { template: '<div><slot /></div>' },
      Loading: true,
    },
  };
}

async function setup(components = [component], existingValues: ComponentValueOverride[] = [], dispatch = vi.fn(), mode: 'manage' | 'install' = 'manage') {
  const wrapper = mount(BlueprintCustomizeStep, {
    props: { components, existingValues, mode, targetNamespace: 'deployment-ns' },
    global: mountGlobal(dispatch),
  });
  wrappers.push(wrapper);
  await flushPromises();
  return { wrapper, dispatch };
}

function submitted(wrapper: ReturnType<typeof mount>): ComponentValueOverride[] {
  const events = wrapper.emitted('update:modelValue')!;
  return events[events.length - 1][0] as ComponentValueOverride[];
}
const latestValid = (wrapper: ReturnType<typeof mount>) => wrapper.emitted('update:valid')!.at(-1)![0];
// The extension build type-checks .vue imports through a shim that drops the
// component's declared props, so give setProps the one prop these tests change.
function setModelValue(wrapper: ReturnType<typeof mount>, modelValue: ComponentValueOverride[]) {
  return (wrapper as unknown as { setProps(props: { modelValue: ComponentValueOverride[] }): Promise<void> }).setProps({ modelValue });
}

describe('Blueprint component questions with the Rancher renderer', () => {
  it('reflects edits made in the shared setup when returning from component configuration', async () => {
    const { wrapper } = await setup();
    await setModelValue(wrapper, [{ componentName: 'ollama', values: { ingress: { host: 'shared.example.com' } } }]);
    await flushPromises();
    expect((wrapper.get('[data-testid="string-input-ingress.host"] input').element as HTMLInputElement).value).toBe('shared.example.com');
  });

  it('does not mutate blueprint defaults when editing a form after a shared answer changes', async () => {
    const blueprint: BlueprintComponent = {
      chartRepo: 'repo', chartName: 'backend', chartVersion: '1.0.0',
      values: { shared: { host: 'old.example.com' }, nested: { host: 'default.example.com' } },
      questions: { questions: [
        { variable: 'shared.host', type: 'string' },
        { variable: 'nested.host', type: 'string' },
      ] },
    };
    const { wrapper } = await setup([blueprint], [], vi.fn(), 'install');
    await setModelValue(wrapper, [{ componentName: 'backend', values: { shared: { host: 'shared.example.com' } } }]);
    await flushPromises();
    await wrapper.get('[data-testid="string-input-nested.host"] input').setValue('installed.example.com');
    await flushPromises();
    expect(blueprint.values?.nested.host).toBe('default.example.com');
    expect(submitted(wrapper)).toEqual([{
      componentName: 'backend',
      values: { shared: { host: 'shared.example.com' }, nested: { host: 'installed.example.com' } },
    }]);
  });

  it('applies shared setup answers to multiple components, preserving existing overrides and later edits', async () => {
    const frontend: BlueprintComponent = { chartRepo: 'repo', chartName: 'frontend', chartVersion: '1.0.0', values: { service: { type: 'ClusterIP' } } };
    const existingValues: ComponentValueOverride[] = [{ componentName: 'ollama', enabled: false, values: { ingress: { host: 'old.example.com' } } }];
    const wrapper = mount(BlueprintQuestionsStep, {
      props: {
        questions: { questions: [
          { component: 'ollama', variable: 'ingress.host', type: 'string', required: true },
          { component: 'frontend', variable: 'service.type', type: 'string' },
        ] },
        components: [component, frontend], existingValues, modelValue: existingValues,
        mode: 'manage', targetNamespace: 'deployment-ns',
      },
      global: mountGlobal(),
    });
    wrappers.push(wrapper);
    await flushPromises();
    expect((wrapper.get('[data-testid="string-input-ollama.ingress.host"] input').element as HTMLInputElement).value).toBe('old.example.com');
    await wrapper.get('[data-testid="string-input-ollama.ingress.host"] input').setValue('new.example.com');
    await wrapper.get('[data-testid="string-input-frontend.service.type"] input').setValue('LoadBalancer');
    const overrides = wrapper.emitted('update:modelValue')!.at(-1)![0] as ComponentValueOverride[];
    expect(overrides).toEqual([
      { componentName: 'ollama', enabled: false, values: { ingress: { host: 'new.example.com' } } },
      { componentName: 'frontend', values: { service: { type: 'LoadBalancer' } } },
    ]);
    expect(wrapper.emitted('update:valid')!.at(-1)![0]).toBe(true);
    expect(component.values?.ingress.host).toBe('initial.example.com');
  });

  it('blocks shared questions that target a missing component', async () => {
    const wrapper = mount(BlueprintQuestionsStep, {
      props: {
        questions: { questions: [{ component: 'missing', variable: 'replicas', type: 'int' }] },
        components: [component], existingValues: [], modelValue: [], mode: 'install', targetNamespace: 'deployment-ns',
      },
      global: mountGlobal(),
    });
    wrappers.push(wrapper);
    expect(wrapper.text()).toContain('suseai.wizard.questions.questionsTargets');
    expect(wrapper.findComponent(ValuesStep).exists()).toBe(false);
    expect(wrapper.emitted('update:valid')!.at(-1)![0]).toBe(false);
  });

  it('uses embedded questions without fetching charts and persists in-place edits as minimal overrides', async () => {
    const { wrapper, dispatch } = await setup();
    expect(dispatch).not.toHaveBeenCalled();
    await wrapper.get('[data-testid="string-input-ingress.host"] input').setValue('new.example.com');
    expect(submitted(wrapper)).toEqual([{
      componentName: 'ollama', values: { ingress: { host: 'new.example.com' }, gpu: { enabled: false } },
    }]);
    expect(component.values?.ingress.host).toBe('initial.example.com');
    expect(latestValid(wrapper)).toBe(true);

    await wrapper.get('[data-testid="boolean-input-gpu.enabled"] input').setValue(true);
    await flushPromises();
    expect(submitted(wrapper)[0].values?.gpu).toEqual({ enabled: true, count: 1 });
    await wrapper.get('[data-testid="int-input-gpu.count"] input').setValue('0');
    expect(latestValid(wrapper)).toBe(false);
    await wrapper.get('[data-testid="int-input-gpu.count"] input').setValue('2');
    expect(latestValid(wrapper)).toBe(true);
    await wrapper.get('[data-testid="int-input-gpu.count"] input').setValue('');
    expect(latestValid(wrapper)).toBe(false);
    await wrapper.get('[data-testid="int-input-gpu.count"] input').setValue('2');
    expect(latestValid(wrapper)).toBe(true);
    await wrapper.get('[data-testid="boolean-input-gpu.enabled"] input').setValue(false);
    await flushPromises();
    expect(submitted(wrapper)[0].values?.gpu).toEqual({ enabled: false });
  });

  it('preserves unexposed values through YAML switching and blocks invalid YAML and required answers', async () => {
    const { wrapper } = await setup();
    const values = wrapper.getComponent(ValuesStep);
    await values.findAll('button').find((button) => button.text() === 'YAML')!.trigger('click');
    const editor = wrapper.get('textarea');
    expect(editor.element.value).toContain('untouched:');
    await editor.setValue('ingress:\n  host: changed.example.com\nuntouched:\n  array: [3, 4]\n');
    await values.findAll('button').find((button) => button.text() === 'Form')!.trigger('click');
    expect((wrapper.get('[data-testid="string-input-ingress.host"] input').element as HTMLInputElement).value).toBe('changed.example.com');
    expect(submitted(wrapper)[0].values?.untouched).toEqual({ array: [3, 4] });
    await wrapper.get('[data-testid="string-input-ingress.host"] input').setValue('');
    expect(latestValid(wrapper)).toBe(false);
    await values.findAll('button').find((button) => button.text() === 'YAML')!.trigger('click');
    await wrapper.get('textarea').setValue('broken: [');
    expect(latestValid(wrapper)).toBe(false);
    await values.findAll('button').find((button) => button.text() === 'Form')!.trigger('click');
    expect(wrapper.find('textarea').exists()).toBe(true);
    await values.findAll('button').find((button) => button.text() === 'Load defaults')!.trigger('click');
    expect(latestValid(wrapper)).toBe(true);
    expect(yaml.load(wrapper.get('textarea').element.value)).toEqual({
      ...component.values, gpu: { enabled: false },
    });
  });

  it.each(['int', 'float'])('clears optional %s answers without retaining stale numbers or restoring defaults', async (type) => {
    const numeric: BlueprintComponent = {
      chartRepo: 'repo', chartName: 'numeric', chartVersion: '1.0.0',
      values: { optional: 3, required: 2, untouched: { array: [1, 2] } },
      questions: { questions: [
        { variable: 'optional', type, default: 4, min: 0 },
        { variable: 'required', type, required: true },
      ] },
    };
    const { wrapper } = await setup([numeric]);
    const input = () => wrapper.get(`[data-testid="${type}-input-optional"] input`);
    const required = () => wrapper.get(`[data-testid="${type}-input-required"] input`);
    const switchView = (view: string) => wrapper.getComponent(ValuesStep).findAll('button').find((button) => button.text() === view)!.trigger('click');

    await input().setValue('');
    expect(latestValid(wrapper)).toBe(true);
    expect(submitted(wrapper)).toEqual([{ componentName: 'numeric', values: { optional: null } }]);
    await switchView('YAML');
    expect(yaml.load(wrapper.get('textarea').element.value)).toEqual({ ...numeric.values, optional: null });
    await switchView('Form');
    expect((input().element as HTMLInputElement).value).toBe('');

    await required().setValue('');
    expect(latestValid(wrapper)).toBe(false);
    expect(submitted(wrapper)[0].values?.required).toBeNull();
    await required().setValue('2');
    expect(latestValid(wrapper)).toBe(true);

    for (const draft of ['invalid', '3invalid', ...(type === 'int' ? ['1.5'] : [])]) {
      await input().setValue(draft);
      expect(latestValid(wrapper)).toBe(false);
      await switchView('YAML');
      expect(wrapper.find('textarea').exists()).toBe(false);
    }
    await input().setValue(type === 'int' ? '0' : '0.5');
    expect(latestValid(wrapper)).toBe(true);
    expect(submitted(wrapper)[0].values?.optional).toBe(type === 'int' ? 0 : 0.5);

    await input().setValue('invalid');
    await switchView('Load defaults');
    expect(latestValid(wrapper)).toBe(true);
    expect((input().element as HTMLInputElement).value).toBe('3');
  });

  it('keeps invalid authoring YAML blocked through a pending and failed defaults reload, then recovers on success', async () => {
    let rejectLoad!: (error: Error) => void;
    vi.mocked(fetchChartDefaultValues).mockImplementationOnce(() => new Promise((_resolve, reject) => {
      rejectLoad = reject;
    }));
    const wrapper = mount(BlueprintConfigStep, {
      props: { components: [{ ...component, questions: { questions: [] }, values: { replicas: 2 } }] },
      global: mountGlobal(),
    });
    wrappers.push(wrapper);
    await flushPromises();
    await wrapper.get('textarea').setValue('broken: [');
    expect(latestValid(wrapper)).toBe(false);
    const loadDefaults = () => wrapper.findAll('button').find((button) => button.text() === 'Load defaults')!.trigger('click');

    await loadDefaults();
    expect(latestValid(wrapper)).toBe(false);
    expect(wrapper.get('textarea').element.value).toBe('broken: [');
    rejectLoad(new Error('offline'));
    await flushPromises();
    expect(latestValid(wrapper)).toBe(false);
    expect(wrapper.get('textarea').element.value).toBe('broken: [');
    expect(wrapper.text()).toContain('suseai.wizard.questions.loadFailed');
    expect(wrapper.emitted('update:components')).toBeUndefined();

    vi.mocked(fetchChartDefaultValues).mockResolvedValueOnce('replicas: 2\n');
    await loadDefaults();
    await flushPromises();
    expect(latestValid(wrapper)).toBe(true);
    expect(yaml.load(wrapper.get('textarea').element.value)).toEqual({ replicas: 2 });
    expect(wrapper.text()).not.toContain('suseai.wizard.questions.loadFailed');
  });

  it('validates collapsed components and skips excluded components', async () => {
    const other = { ...component, chartName: 'other', values: {}, questions: { questions: [
      { variable: 'required', type: 'string', required: true, group: 'Other' },
      { variable: 'replicas', type: 'int', default: 2, group: 'Defaults' },
    ] } };
    const { wrapper } = await setup([component, other]);
    expect(latestValid(wrapper)).toBe(false);
    expect(submitted(wrapper).find((override) => override.componentName === 'other')?.values).toEqual({ replicas: 2 });
    await wrapper.findAll('.panel-checkbox input')[1].setValue(false);
    expect(latestValid(wrapper)).toBe(true);
    await wrapper.findAll('.panel-checkbox input')[1].setValue(true);
    expect(latestValid(wrapper)).toBe(false);
  });

  it('retains existing answers instead of applying defaults again', async () => {
    const { wrapper } = await setup([component], [{ componentName: 'ollama', values: { gpu: { enabled: true, count: 4 } } }]);
    expect((wrapper.get('[data-testid="int-input-gpu.count"] input').element as HTMLInputElement).value).toBe('4');
    expect(latestValid(wrapper)).toBe(true);
  });

  it('does not reapply defaults after an unrelated chart finishes loading', async () => {
    let resolveChart!: (source: unknown) => void;
    const dispatch = vi.fn().mockImplementation((action: string) => action === 'catalog/getVersionInfo'
      ? new Promise((resolve) => { resolveChart = resolve; }) : Promise.resolve());
    const { questions: _questions, ...withoutQuestions } = component;
    const { wrapper } = await setup([component, { ...withoutQuestions, chartName: 'other' }], [], dispatch);
    const values = wrapper.findAllComponents(ValuesStep)[0];
    await values.findAll('button').find((button) => button.text() === 'YAML')!.trigger('click');
    await values.get('textarea').setValue('ingress:\n  host: kept.example.com\n');
    expect(values.get('textarea').element.value).not.toContain('gpu:');
    resolveChart({ questions: { questions: [] } });
    await flushPromises();
    expect(values.get('textarea').element.value).not.toContain('gpu:');
    expect(submitted(wrapper).find((override) => override.componentName === 'ollama')?.values).toEqual({
      ingress: { host: 'kept.example.com' },
    });
  });

  it('falls back to chart questions only when Blueprint questions are absent, and respects empty documents', async () => {
    const dispatch = vi.fn().mockImplementation(async (action: string) => action === 'catalog/getVersionInfo'
      ? { questions: { questions: [{ variable: 'chartOnly', type: 'string' }] } } : undefined);
    const { questions: _questions, ...withoutQuestions } = component;
    const { wrapper } = await setup([withoutQuestions, { ...component, chartName: 'empty', questions: { questions: [] } }], [], dispatch);
    expect(dispatch).toHaveBeenCalledTimes(2);
    expect(wrapper.find('[data-testid="string-input-chartOnly"]').exists()).toBe(true);
    expect(wrapper.findAll('textarea')).toHaveLength(1);
  });

  it('does not block on required chart questions answered by the chart values.yaml', async () => {
    const dispatch = vi.fn().mockImplementation(async (action: string) => action === 'catalog/getVersionInfo'
      ? { questions: { questions: [{ variable: 'fromChartValues', type: 'string', required: true }] } } : undefined);
    const { questions: _questions, ...withoutQuestions } = component;
    const { wrapper } = await setup([withoutQuestions], [], dispatch);
    expect(latestValid(wrapper)).toBe(true);
  });
});

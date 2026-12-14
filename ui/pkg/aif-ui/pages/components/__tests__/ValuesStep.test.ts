// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest';
import { mount } from '@vue/test-utils';
import ValuesStep from '../wizard/ValuesStep.vue';
import { wizardMountGlobal } from './wizard-mount';

vi.mock('@shell/components/YamlEditor', () => ({ default: { template: '<div />' }, EDITOR_MODES: {} }));
// Like Rancher's Questions, edits its value in place and then emits updated.
vi.mock('@shell/components/Questions', () => ({
  default: {
    props: ['value'],
    emits: ['updated'],
    template: '<button class="edit-in-place" @click="value.replicas = 5; $emit(\'updated\')" />',
  },
}));
vi.mock('@shell/components/Loading', () => ({ default: { template: '<div />' } }));
vi.mock('@shell/components/Tabbed', () => ({ default: { template: '<div><slot /></div>' } }));

describe('ValuesStep', () => {
  it('warns that the version changed after values were edited', () => {
    const wrapper = mount(ValuesStep, {
      props: {
        values: {}, chartRepo: 'r', chartName: 'c', chartVersion: '1.0.0', loadingValues: false, versionDirty: true, hasQuestions: false, questionsSource: null, questionsLoading: false, ignoreVariables: [], targetNamespace: '', mode: 'install', inStore: 'cluster',
      },
      global: wizardMountGlobal(),
    });

    expect(wrapper.text()).toContain('Version changed after you edited values.');
  });

  it('emits form edits as new objects without mutating the parent values', async () => {
    const values = { replicas: 1, nested: { kept: true } };
    const wrapper = mount(ValuesStep, {
      props: {
        values, chartRepo: 'r', chartName: 'c', chartVersion: '1.0.0', loadingValues: false, versionDirty: false, hasQuestions: true,
        questionsSource: { questions: { questions: [{ variable: 'replicas', type: 'int' }] } }, questionsLoading: false,
        ignoreVariables: [], targetNamespace: '', mode: 'install', inStore: 'cluster',
      },
      global: wizardMountGlobal(),
    });

    await wrapper.get('.edit-in-place').trigger('click');
    await wrapper.vm.$nextTick();

    expect(values).toEqual({ replicas: 1, nested: { kept: true } });
    expect(wrapper.emitted('update:values')).toEqual([[{ replicas: 5, nested: { kept: true } }]]);
    expect(wrapper.emitted('values-edited')).toHaveLength(1);
  });
});

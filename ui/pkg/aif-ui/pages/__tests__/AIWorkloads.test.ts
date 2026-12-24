// @vitest-environment jsdom
import {
  afterEach, beforeEach, describe, expect, it, vi,
} from 'vitest';
import { flushPromises, mount } from '@vue/test-utils';
import type { ComponentCustomProperties } from 'vue';
import AIWorkloads from '../AIWorkloads.vue';
import { listAIWorkloads, upgradeAIWorkload } from '../../utils/operator-api';
import { findBlueprint, groupBlueprintsByFamily, listBlueprints } from '../../utils/blueprint-api';
import type { AIWorkload } from '../../types/aiworkload-types';
import type { Blueprint } from '../../types/blueprint-types';
import {
  OPERATOR_UNREACHABLE, checkOperatorConnection, getConnectionError, recheckOperatorConnection,
} from '../../utils/operator-config';

vi.mock('../../utils/operator-api', () => ({
  getCapabilities:    vi.fn().mockResolvedValue({ advancedCustomization: true }),
  listAIWorkloads:    vi.fn(),
  upgradeAIWorkload:  vi.fn(),
  rollbackAIWorkload: vi.fn(),
  retryAIWorkload:    vi.fn(),
}));
vi.mock('../../utils/blueprint-api', async(importOriginal) => {
  const actual = await importOriginal<typeof import('../../utils/blueprint-api')>();
  return {
    ...actual,
    listBlueprints:          vi.fn().mockResolvedValue({ items: [] }),
    groupBlueprintsByFamily: vi.fn(actual.groupBlueprintsByFamily),
    findBlueprint:           vi.fn(actual.findBlueprint),
  };
});
vi.mock('@shell/components/AppModal', () => ({ default: { template: '<div><slot /></div>' } }));
vi.mock('../components/wizard/BlueprintCustomizeStep.vue', () => ({
  default: {
    name: 'BlueprintCustomizeStep',
    props: ['components', 'modelValue', 'status', 'advancedEditable'],
    emits: ['update:valid', 'update:modelValue'],
    template: '<div data-testid="upgrade-configuration" />',
  },
}));
vi.mock('../components/wizard/BlueprintQuestionsStep.vue', () => ({
  default: {
    name: 'BlueprintQuestionsStep',
    props: ['questions', 'components', 'modelValue'],
    emits: ['update:valid', 'update:modelValue'],
    template: '<div data-testid="upgrade-setup" />',
  },
}));
vi.mock('../../utils/operator-config', async(importOriginal) => ({
  ...(await importOriginal<typeof import('../../utils/operator-config')>()),
  checkOperatorConnection:   vi.fn().mockResolvedValue(undefined),
  getConnectionError:        vi.fn(),
  recheckOperatorConnection: vi.fn(),
}));
vi.mock('../../services/cluster-service', () => ({ getClusters: vi.fn().mockResolvedValue([]) }));
vi.mock('../../services/workload-pods', () => ({ fetchWorkloadPodStatus: vi.fn().mockResolvedValue([]) }));

const POLL_MS = 10_000;
// Errors as operatorFetch throws them (toOperatorError).
const unreachable = Object.assign(new Error('Handler disconnected'), { status: 503, code: OPERATOR_UNREACHABLE, unreachable: true });
const forbidden   = Object.assign(new Error('forbidden'), { status: 403, code: 'FORBIDDEN', unreachable: false });

async function mountWorkloads(stubs: Record<string, unknown> = {}) {
  const store = { getters: { 'i18n/t': (key: string) => key }, dispatch: vi.fn() };
  const wrapper = mount(AIWorkloads, {
    global: {
      mocks:  { t: (key: string) => key },
      config: {
        globalProperties: {
          $store: store, $router: { push: vi.fn() }, $route: { params: { cluster: 'local' }, query: {} },
        } as unknown as ComponentCustomProperties,
      },
      stubs: {
        Banner: true, LabeledSelect: true, AppModal: true, BadgeState: true, ...stubs,
      },
    },
  });

  await flushPromises();

  return wrapper;
}

const banner = (wrapper: ReturnType<typeof mount>) => wrapper.findComponent({ name: 'OperatorErrorBanner' });

describe('AI workloads operator banner', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.mocked(checkOperatorConnection).mockClear();
    vi.mocked(listAIWorkloads).mockReset().mockResolvedValue({ items: [] } as any);
    vi.mocked(recheckOperatorConnection).mockReset();
    vi.mocked(getConnectionError).mockReset().mockReturnValue(OPERATOR_UNREACHABLE);
  });

  describe('configured Blueprint upgrades', () => {
    const workload: AIWorkload = {
      apiVersion: 'ai-factory.suse.com/v1alpha1', kind: 'AIWorkload',
      metadata: { name: 'deployed', namespace: 'default' },
      spec: {
        displayName: 'Deployed Blueprint', targetNamespace: 'target', targetClusters: ['local'], deployStrategy: 'FleetBundle',
        source: { sourceType: 'Blueprint', blueprint: { name: 'rag', version: '1.0.0' } },
        componentValues: [
          { componentName: 'ollama', values: { replicas: 3 } },
          { componentName: 'removed', values: { replicas: 4 } },
        ],
      },
      status: { phase: 'Degraded' },
    };
    const blueprint = (version: string, names: string[]): Blueprint => ({
      apiVersion: 'ai-factory.suse.com/v1alpha1', kind: 'Blueprint',
      metadata: { name: `rag-${version}`, labels: { 'ai-factory.suse.com/blueprint-name': 'rag' } },
      spec: {
        displayName: 'RAG', version,
        components: names.map((chartName) => ({
          chartName, chartRepo: 'repo', chartVersion: version,
          values: { replicas: 1 }, questions: { questions: [{ variable: 'replicas', type: 'int' }] },
        })),
      },
    });
    let wrapper: Awaited<ReturnType<typeof mountWorkloads>>;
    beforeEach(async () => {
      vi.mocked(getConnectionError).mockReturnValue(null);
      vi.mocked(listAIWorkloads).mockResolvedValue({ items: [workload] });
      vi.mocked(listBlueprints).mockResolvedValue({ items: [blueprint('1.0.0', ['ollama', 'removed']), blueprint('2.0.0', ['ollama', 'added'])] });
      vi.mocked(upgradeAIWorkload).mockReset().mockResolvedValue({ status: 'accepted', targetVersion: '2.0.0' });
      wrapper = await mountWorkloads();
      await wrapper.findAll('button').find((button) => button.text() === 'Upgrade')!.trigger('click');
      await flushPromises();
    });
    afterEach(() => wrapper.unmount());

    it('uses the target version, requires validation/review, and submits overrides with the upgrade', async () => {
      const select = wrapper.findComponent({ name: 'LabeledSelect' });
      select.vm.$emit('update:value', '2.0.0');
      await flushPromises();
      const configuration = wrapper.getComponent({ name: 'BlueprintCustomizeStep' });
      expect(configuration.props('components').map((component: { chartName: string }) => component.chartName)).toEqual(['ollama', 'added']);
      expect(configuration.props('modelValue')).toEqual([{ componentName: 'ollama', values: { replicas: 3 } }]);
      expect(configuration.props('status')).toEqual(workload.status);
      expect(configuration.props('advancedEditable')).toBe(true);
      expect(wrapper.text()).toContain('removed');
      const review = wrapper.findAll('button').find((button) => button.text() === 'Review' || button.text() === 'suseai.wizard.steps.review')!;
      expect(review.attributes('disabled')).toBeDefined();
      configuration.vm.$emit('update:valid', true);
      configuration.vm.$emit('update:modelValue', [{ componentName: 'ollama', values: { replicas: 5 } }]);
      await flushPromises();
      await review.trigger('click');
      expect(upgradeAIWorkload).not.toHaveBeenCalled();
      await wrapper.findAll('button').filter((button) => button.text() === 'Upgrade').at(-1)!.trigger('click');
      await flushPromises();
      expect(upgradeAIWorkload).toHaveBeenCalledWith('default', 'deployed', '2.0.0', [{ componentName: 'ollama', values: { replicas: 5 } }]);
      expect(wrapper.find('[data-testid="upgrade-configuration"]').exists()).toBe(false);
      expect(workload.spec.componentValues![0].values).toEqual({ replicas: 3 });
    });

    it('asks the target version\'s shared setup questions before Configuration and enforces them', async () => {
      const withSetup = blueprint('2.0.0', ['ollama']);
      withSetup.spec.questions = { questions: [{ component: 'ollama', variable: 'replicas', type: 'int', required: true }] };
      withSetup.spec.components[0].values = {};
      vi.mocked(listBlueprints).mockResolvedValue({ items: [blueprint('1.0.0', ['ollama', 'removed']), withSetup] });
      wrapper.unmount();
      wrapper = await mountWorkloads();
      await wrapper.findAll('button').find((button) => button.text() === 'Upgrade')!.trigger('click');
      await flushPromises();
      wrapper.findComponent({ name: 'LabeledSelect' }).vm.$emit('update:value', '2.0.0');
      await flushPromises();

      const setupStep = wrapper.getComponent({ name: 'BlueprintQuestionsStep' });
      expect(wrapper.findComponent({ name: 'BlueprintCustomizeStep' }).exists()).toBe(false);
      const next = () => wrapper.findAll('button').find((button) => button.text() === 'suseai.wizard.steps.configuration')!;
      // The workload's existing override (replicas: 3) answers the required question.
      expect(next().attributes('disabled')).toBeUndefined();
      setupStep.vm.$emit('update:modelValue', [{ componentName: 'ollama', values: { replicas: 4 } }]);
      await flushPromises();
      await next().trigger('click');

      const configuration = wrapper.getComponent({ name: 'BlueprintCustomizeStep' });
      expect(configuration.props('modelValue')).toEqual([{ componentName: 'ollama', values: { replicas: 4 } }]);
      configuration.vm.$emit('update:valid', true);
      configuration.vm.$emit('update:modelValue', []);
      await flushPromises();
      const review = () => wrapper.findAll('button').find((button) => button.text() === 'suseai.wizard.steps.review')!;
      expect(review().attributes('disabled')).toBeDefined();
      configuration.vm.$emit('update:modelValue', [{ componentName: 'ollama', values: { replicas: 5 } }]);
      await flushPromises();
      await review().trigger('click');
      await wrapper.findAll('button').filter((button) => button.text() === 'Upgrade').at(-1)!.trigger('click');
      await flushPromises();
      expect(upgradeAIWorkload).toHaveBeenCalledWith('default', 'deployed', '2.0.0', [{ componentName: 'ollama', values: { replicas: 5 } }]);
    });

    it('cancels without saving configuration', async () => {
      await wrapper.findAll('button').find((button) => button.text() === 'Cancel')!.trigger('click');
      expect(upgradeAIWorkload).not.toHaveBeenCalled();
    });

    it('warns about dropped overrides even when the previous Blueprint version is unavailable', async () => {
      wrapper.unmount();
      vi.mocked(listBlueprints).mockResolvedValue({ items: [blueprint('2.0.0', ['ollama', 'added'])] });
      wrapper = await mountWorkloads();
      await wrapper.findAll('button').find((button) => button.text() === 'Upgrade')!.trigger('click');
      wrapper.findComponent({ name: 'LabeledSelect' }).vm.$emit('update:value', '2.0.0');
      await flushPromises();
      expect(wrapper.text()).toContain('removed');
      expect(wrapper.getComponent({ name: 'BlueprintCustomizeStep' }).props('modelValue')).toEqual([
        { componentName: 'ollama', values: { replicas: 3 } },
      ]);
    });
  });
  afterEach(() => vi.useRealTimers());

  it('clears the banner and loads the workloads once the poll finds the operator back', async() => {
    const wrapper = await mountWorkloads();

    expect(banner(wrapper).exists()).toBe(true);
    expect(listAIWorkloads).not.toHaveBeenCalled();

    vi.mocked(recheckOperatorConnection).mockResolvedValue(true);
    vi.mocked(getConnectionError).mockReturnValue(null);
    await vi.advanceTimersByTimeAsync(POLL_MS);
    await flushPromises();

    expect(recheckOperatorConnection).toHaveBeenCalledTimes(1);
    expect(listAIWorkloads).toHaveBeenCalled();
    expect(banner(wrapper).exists()).toBe(false);
  });

  it('keeps the banner and loads nothing while the operator stays unreachable', async() => {
    const wrapper = await mountWorkloads();

    vi.mocked(recheckOperatorConnection).mockResolvedValue(false);
    await vi.advanceTimersByTimeAsync(POLL_MS);
    await flushPromises();

    expect(recheckOperatorConnection).toHaveBeenCalledTimes(1);
    expect(listAIWorkloads).not.toHaveBeenCalled();
    expect(banner(wrapper).exists()).toBe(true);
  });

  it('shows the banner when the operator stops answering while the page is open, and clears it once it is back', async() => {
    vi.mocked(getConnectionError).mockReturnValue(null);
    const wrapper = await mountWorkloads();

    expect(banner(wrapper).exists()).toBe(false);

    vi.mocked(listAIWorkloads).mockRejectedValueOnce(unreachable);
    await vi.advanceTimersByTimeAsync(POLL_MS);
    await flushPromises();

    expect(banner(wrapper).exists()).toBe(true);

    vi.mocked(recheckOperatorConnection).mockResolvedValue(true);
    await vi.advanceTimersByTimeAsync(POLL_MS);
    await flushPromises();

    expect(recheckOperatorConnection).toHaveBeenCalledTimes(1);
    expect(banner(wrapper).exists()).toBe(false);
  });

  it('keeps an error the operator answered out of the banner during the poll', async() => {
    vi.mocked(getConnectionError).mockReturnValue(null);
    const wrapper = await mountWorkloads();

    vi.mocked(listAIWorkloads).mockRejectedValueOnce(forbidden);
    await vi.advanceTimersByTimeAsync(POLL_MS);
    await flushPromises();

    expect(banner(wrapper).exists()).toBe(false);
  });

  it('polls the workloads without re-checking the connection while the operator is reachable', async() => {
    vi.mocked(getConnectionError).mockReturnValue(null);
    await mountWorkloads();
    vi.mocked(listAIWorkloads).mockClear();

    await vi.advanceTimersByTimeAsync(POLL_MS);
    await flushPromises();

    expect(recheckOperatorConnection).not.toHaveBeenCalled();
    expect(listAIWorkloads).toHaveBeenCalledTimes(1);
  });
});

describe('AI workloads minimum safe version', () => {
  const bp = (version: string, rollback?: 'Disabled') => ({ metadata: { name: `rag-${ version }` }, spec: { version, rollback, components: [] } });
  const blueprints = [bp('3.0.0'), bp('2.0.0', 'Disabled'), bp('1.0.0')];
  const workload = (version: string, deployed: string, minimumSafeVersion?: string, conditions?: unknown[]) => ({
    metadata: { name: 'rag', namespace: 'ns' },
    spec:     { displayName: 'RAG', targetNamespace: 't', source: { sourceType: 'Blueprint', blueprint: { name: 'rag', version } } },
    status:   {
      phase: 'Running', deployedSource: { version: deployed, renderDigest: 'd', certifiedAt: '' }, minimumSafeVersion, conditions,
    },
  });

  beforeEach(() => {
    vi.mocked(getConnectionError).mockReturnValue(null);
    vi.mocked(upgradeAIWorkload).mockClear();
    vi.mocked(listBlueprints).mockResolvedValue({ items: blueprints } as any);
    vi.mocked(groupBlueprintsByFamily).mockReturnValue(new Map([['rag', blueprints]]) as any);
    vi.mocked(findBlueprint).mockImplementation(((_items: unknown, _name: string, version: string) => blueprints.find((b) => b.spec.version === version) || null) as any);
  });

  const rollbackButton = (wrapper: ReturnType<typeof mount>) => wrapper.findAll('button').find((b) => b.text().includes('Roll Back'))!;

  it('disables Roll Back with the floor when the deployed version is below minimumSafeVersion', async() => {
    vi.mocked(listAIWorkloads).mockResolvedValue({ items: [workload('3.0.0', '1.0.0', 'rag@3.0.0')] } as any);
    const wrapper = await mountWorkloads();

    expect(rollbackButton(wrapper).attributes('disabled')).toBeDefined();
    expect(rollbackButton(wrapper).attributes('title')).toBe('suseai.workloads.rollbackBelowMinimumSafe');
  });

  it('keeps Roll Back enabled at or above minimumSafeVersion', async() => {
    vi.mocked(listAIWorkloads).mockResolvedValue({ items: [workload('3.0.0', '1.0.0', 'rag@1.0.0')] } as any);
    const wrapper = await mountWorkloads();

    expect(rollbackButton(wrapper).attributes('disabled')).toBeUndefined();
  });

  const retryButton = (wrapper: ReturnType<typeof mount>) => wrapper.findAll('button').find((b) => b.text().includes('Retry'));
  const unpinned = { type: 'BundleVersionMismatch', status: 'True', reason: 'UnpinnedChartDeployed' };

  it('offers Retry on a running workload whose components wait for a Retry to restore their pinned charts', async() => {
    vi.mocked(listAIWorkloads).mockResolvedValue({ items: [workload('3.0.0', '3.0.0', undefined, [unpinned])] } as any);
    const wrapper = await mountWorkloads();

    expect(retryButton(wrapper)).toBeDefined();
  });

  it('does not offer Retry on a running workload otherwise', async() => {
    const pending = { ...unpinned, reason: 'BundleVersionRepairPending' };

    vi.mocked(listAIWorkloads).mockResolvedValue({ items: [workload('3.0.0', '3.0.0', undefined, [pending])] } as any);
    const wrapper = await mountWorkloads();

    expect(retryButton(wrapper)).toBeUndefined();
  });

  it('disables upgrade targets the operator would refuse', async() => {
    const w = workload('3.0.0', '3.0.0', 'rag@2.0.0');
    vi.mocked(listAIWorkloads).mockResolvedValue({ items: [w] } as any);
    const wrapper = await mountWorkloads({ AppModal: { template: '<div><slot /></div>' } });
    const vm = wrapper.vm as any;

    vm.openUpgradeModal(w);
    expect(vm.upgradeVersionSelectOptions.map((o: any) => [o.value, o.disabled])).toEqual([
      // 2.0.0 disables rollback; 1.0.0 is below the floor.
      ['3.0.0', false], ['2.0.0', true], ['1.0.0', true],
    ]);
    const reviewButton = () => wrapper.findAll('button').find((b) => b.text() === 'suseai.wizard.steps.review')!;
    vm.upgradeModal.selectedVersion = '1.0.0';
    await flushPromises();
    expect(vm.upgradeTargetBlocked).toBe(true);
    vm.upgradeModal.valid = true;
    await flushPromises();
    expect(reviewButton().attributes('disabled')).toBeDefined();
    vm.upgradeModal.step = 'review';
    await vm.executeUpgrade();
    expect(upgradeAIWorkload).not.toHaveBeenCalled();
  });
});

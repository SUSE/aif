// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { flushPromises, mount, RouterLinkStub, type VueWrapper } from '@vue/test-utils';
import type { ComponentCustomProperties } from 'vue';
import Overview from '../Overview.vue';
import { fetchManagedRepos } from '../../services/app-collection';
import { getAllClusters } from '../../services/rancher-apps';
import type { AIWorkload } from '../../types/aiworkload-types';
import { BLUEPRINT_NAME_LABEL, type Blueprint } from '../../types/blueprint-types';
import { listAIWorkloads } from '../../utils/operator-api';
import { listBlueprints } from '../../utils/blueprint-api';
import { listCatalogs } from '../../utils/catalog-api';
import { getConnectionError, OPERATOR_UNREACHABLE, recheckOperatorConnection } from '../../utils/operator-config';

vi.mock('../../utils/operator-api', () => ({ listAIWorkloads: vi.fn() }));
vi.mock('../../utils/blueprint-api', async(importOriginal) => ({
  ...(await importOriginal<typeof import('../../utils/blueprint-api')>()),
  listBlueprints: vi.fn(),
}));
vi.mock('../../utils/catalog-api', async(importOriginal) => ({
  ...(await importOriginal<typeof import('../../utils/catalog-api')>()),
  listCatalogs: vi.fn(),
}));
vi.mock('../../utils/operator-config', async(importOriginal) => ({
  ...(await importOriginal<typeof import('../../utils/operator-config')>()),
  checkOperatorConnection: vi.fn(),
  getConnectionError: vi.fn(),
  recheckOperatorConnection: vi.fn(),
}));
vi.mock('../../services/app-collection', () => ({ fetchManagedRepos: vi.fn() }));
vi.mock('../../services/rancher-apps', () => ({ getAllClusters: vi.fn() }));

const apiVersion = 'ai-factory.suse.com/v1alpha1';
const definition: Blueprint = {
  apiVersion, kind: 'Blueprint',
  metadata: { name: 'endpoint-1-0-1', labels: { [BLUEPRINT_NAME_LABEL]: 'endpoint' } },
  spec: {
    displayName: 'Inference Endpoint', version: '1.0.1',
    components: ['litellm', 'vllm', 'disabled'].map(chartName => ({
      chartName, chartRepo: 'test', chartVersion: '1.0.0',
      targetNamespace: chartName === 'vllm' ? 'models' : undefined,
    })),
  },
};

function endpoint(name: string, version = '1.0.1'): AIWorkload {
  return {
    apiVersion, kind: 'AIWorkload',
    metadata: { name, namespace: 'team', uid: name, generation: 2 },
    spec: {
      displayName: name, targetNamespace: 'target', targetClusters: ['c-east', 'c-west'],
      source: { sourceType: 'Blueprint', blueprint: { name: 'endpoint', version } },
      componentValues: [{ componentName: 'disabled', enabled: false }],
    },
    status: {
      phase: 'Degraded', observedGeneration: 2,
      deployedSource: { version: '1.0.0', renderDigest: 'previous', certifiedAt: '2026-01-10T01:00:00Z' },
      clusterStatuses: [{ clusterId: 'c-east', phase: 'Running' }, { clusterId: 'c-west', phase: 'Failed' }],
      componentStatuses: [
        { clusterId: 'c-east', componentName: 'litellm', phase: 'Running' },
        { clusterId: 'c-east', componentName: 'vllm', phase: 'Running' },
        { clusterId: 'c-west', componentName: 'litellm', phase: 'Running' },
        { clusterId: 'c-west', componentName: 'vllm', phase: 'Failed', message: 'Install failed', releaseName: 'demo-vllm' },
      ],
    },
  };
}

function direct(): AIWorkload {
  return {
    apiVersion, kind: 'AIWorkload', metadata: { name: 'direct', namespace: 'apps' },
    spec: {
      displayName: 'direct', targetNamespace: 'apps', targetClusters: ['c-east'],
      source: { sourceType: 'App', app: { chartName: 'chat', chartRepo: 'test', chartVersion: '1.1.0', release: 'chat-demo' } },
    },
    status: { phase: 'Unknown' },
  };
}

const dispatch = vi.fn();
let wrapper: VueWrapper;
async function render(items: AIWorkload[] = [endpoint('demo')]) {
  vi.mocked(listAIWorkloads).mockResolvedValue({ items });
  wrapper = mount(Overview, {
    attachTo: document.body,
    global: {
      config: {
        globalProperties: {
          t: (key: string) => key,
          $store: { getters: {}, dispatch }, $route: { params: { cluster: 'local' } },
        } as unknown as ComponentCustomProperties,
      },
      stubs: { RouterLink: RouterLinkStub, Banner: { template: '<div><slot /></div>' }, Loading: true },
    },
  });
  await flushPromises();
}

async function tick() {
  await vi.advanceTimersByTimeAsync(10_000);
  await flushPromises();
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.resetAllMocks();
  vi.mocked(getConnectionError).mockReturnValue(null);
  vi.mocked(getAllClusters).mockResolvedValue([{ id: 'c-west', name: 'West', ready: true }, { id: 'c-east', name: 'East', ready: true }]);
  vi.mocked(listBlueprints).mockResolvedValue({ items: [definition] });
  vi.mocked(listCatalogs).mockResolvedValue({
    items: ['alpha', 'beta'].map(name => ({
      apiVersion, kind: 'BlueprintCatalog', metadata: { name }, spec: { blueprints: [{ name: 'endpoint' }] },
    })),
  });
  vi.mocked(fetchManagedRepos).mockResolvedValue([]);
});

afterEach(() => {
  wrapper?.unmount();
  vi.useRealTimers();
});

describe('Overview deployment triage', () => {
  it('opens the failing destination and component in two clicks and keeps the filter and focus', async() => {
    await render([direct(), endpoint('demo')]);
    const degraded = wrapper.get('[data-phase="Degraded"]');
    await degraded.trigger('click');
    expect(degraded.attributes('aria-pressed')).toBe('true');
    expect(wrapper.get('[role="status"]').text()).toContain('1 of 2 workloads');
    const summary = wrapper.get<HTMLButtonElement>('.summary');
    expect(summary.text()).toContain('West (c-west) · vllm · Failed');
    summary.element.focus();
    await summary.trigger('click');
    expect(summary.attributes('aria-expanded')).toBe('true');
    expect(summary.attributes('aria-controls')).toBe(wrapper.get('.detail').attributes('id'));
    const detail = wrapper.get('.detail');
    expect(detail.text()).toContain('Requested 1.0.1');
    expect(detail.text()).toContain('Last certified 1.0.0');
    expect(detail.text()).toContain('3 of 4 reported placements running');
    expect(detail.text()).not.toContain('disabled');
    expect(detail.get('td.flagged').text()).toContain('Install failed');
    expect(detail.get('td.flagged').text()).toContain('demo-vllm');
    expect(detail.get('td.flagged').getComponent(RouterLinkStub).props('to')).toBe('/c/c-west/explorer/namespace/models');
    await tick();
    expect(document.activeElement).toBe(summary.element);
    expect(wrapper.get('.matrix').attributes('aria-label')).toContain('demo');
    await summary.trigger('click');
    expect(document.activeElement).toBe(summary.element);
    expect(wrapper.find('.detail').exists()).toBe(false);
    expect(degraded.attributes('aria-pressed')).toBe('true');
    await wrapper.get('[data-testid="clear-filters"]').trigger('click');
    expect(document.activeElement).toBe(wrapper.get('[data-phase="Running"]').element);
  });

  it('counts a UID once across catalogs, splits versions, and combines table filters', async() => {
    const old = endpoint('old', '1.0.0');
    old.status = { phase: 'Running' };
    await render([endpoint('demo'), endpoint('demo'), old, direct()]);
    expect(wrapper.get('.donut strong').text()).toBe('3');
    expect(wrapper.get('[data-phase="Unknown"] strong').text()).toBe('1');
    expect(wrapper.findAll('[data-group]')).toHaveLength(2);
    expect(wrapper.get('[data-group="endpoint@1.0.1"]').text()).toContain('0 / 1');
    await wrapper.get('[data-group="endpoint@1.0.0"]').trigger('click');
    expect(wrapper.get('.summary').text()).toContain('old');
    await wrapper.get('[data-phase="Degraded"]').trigger('click');
    expect(wrapper.text()).toContain('No workloads match');
    await wrapper.get('[data-group="endpoint@1.0.1"]').trigger('click');
    expect(wrapper.get('.summary').text()).toContain('demo');
    await wrapper.get('[data-testid="clear-filters"]').trigger('click');
    const [namespace, source, catalog] = wrapper.findAll('.filters select');
    for (const id of ['alpha', 'beta']) {
      await catalog.setValue(id);
      expect(wrapper.get('.donut strong').text()).toBe('2');
    }
    await catalog.setValue('');
    await namespace.setValue('apps');
    await source.setValue('App');
    expect(wrapper.get('.donut strong').text()).toBe('1');
    expect(wrapper.find('[data-group]').exists()).toBe(false);
  });

  it('counts target phases independently and never treats a direct app without a matrix as running on a target', async() => {
    await render([endpoint('demo'), direct()]);
    await wrapper.get('[data-view="cluster"]').trigger('click');
    const east = wrapper.get('[data-group="c-east"]');
    expect(east.text()).toContain('1 / 2');
    expect(east.get('.sr-only').text()).toContain('1 No report');
    expect(wrapper.get('[data-group="c-west"] .sr-only').text()).toContain('1 Failed');
    await east.trigger('click');
    const [demo, app] = wrapper.findAll('.summary');
    expect(demo.text()).toContain('Degraded');
    expect(demo.text()).toContain('East (c-east) · Running');
    expect(demo.text()).toContain('vllm · Failed');
    await app.trigger('click');
    expect(wrapper.get('.detail').text()).toContain('Direct app');
    expect(wrapper.get('.detail td').text()).toBe('No report');
    expect(wrapper.get('.detail').getComponent(RouterLinkStub).props('to')).toBe('/c/c-east/apps/catalog.cattle.io.app/apps/chat-demo');
  });

  it('retains unmatched reports, missing components and targets without inventing links', async() => {
    const item = endpoint('ambiguous');
    item.status = { componentStatuses: [{ clusterId: 'West', componentName: 'vllm', phase: 'Failed' }] };
    await render([item]);
    expect(wrapper.get('[data-phase="Unreported"] strong').text()).toBe('1');
    expect(wrapper.get('.matrix').text()).toContain('Outside requested targets');
    expect(wrapper.get('.matrix').text()).toContain('No report');
    expect(wrapper.get('.matrix').findComponent(RouterLinkStub).exists()).toBe(false);
    await wrapper.get('[data-view="cluster"]').trigger('click');
    expect(wrapper.get('[data-group="West"] .sr-only').text()).toContain('1 Failed');
    expect(wrapper.get('[data-group="c-west"] .sr-only').text()).toContain('1 No report');
  });

  it('keeps a running Fleet workload distinct from version certification and telemetry health', async() => {
    const item = endpoint('inference');
    item.spec.deployStrategy = 'FleetBundle';
    item.spec.targetClusters = ['c-west'];
    item.status = {
      phase: 'Running', observedGeneration: 2,
      clusterStatuses: [{ clusterId: 'c-west', phase: 'Running' }],
      componentStatuses: [
        { clusterId: 'c-west', componentName: 'litellm', phase: 'Running' },
        { clusterId: 'c-west', componentName: 'vllm', phase: 'Running' },
      ],
    };
    await render([item]);
    expect(wrapper.text()).toContain('telemetry delivery separately');
    const summary = wrapper.get('.summary');
    expect(summary.text()).toContain('Running');
    if (summary.attributes('aria-expanded') !== 'true') await summary.trigger('click');
    const detail = wrapper.get('.detail').text();
    expect(detail).toContain('Requested 1.0.1');
    expect(detail).toContain('No certified version reported');
    expect(detail).toContain('Check the release in Fleet');
    expect(detail).not.toContain('Last certified 1.0.1');
    expect(detail).toContain('2 of 2 reported placements running');
  });

  it('surfaces Ready=False and a lagging generation without changing the reported phase', async() => {
    const item = endpoint('waiting');
    item.status = {
      phase: 'Running', observedGeneration: 1,
      conditions: [{ type: 'Ready', status: 'False', reason: 'AutoValuePending', observedGeneration: 2 }],
      activeOperation: { type: 'Upgrade', nonce: 'test', state: 'InProgress', requestedAt: '2026-01-20T00:00:00Z' },
    };
    await render([item]);
    expect(wrapper.get('.summary').text()).toContain('Running');
    expect(wrapper.get('.summary').text()).toContain('AutoValuePending');
    expect(wrapper.get('.detail').text()).toContain('Waiting for the requested generation');
    expect(wrapper.get('.detail').text()).toContain('Upgrade · InProgress');
    expect(wrapper.get('.detail').text()).toContain('No component reports');
  });

  it('deduplicates placements, keeps the worst target result and leaves a partial target unreported', async() => {
    const item = endpoint('partial');
    item.status = {
      phase: 'Running',
      clusterStatuses: [{ clusterId: 'c-west', phase: 'Running' }],
      componentStatuses: [
        { clusterId: 'c-west', componentName: 'litellm', phase: 'Failed' },
        { clusterId: 'c-west', componentName: 'litellm', phase: 'Running' },
        { clusterId: 'c-east', componentName: 'vllm', phase: 'Running' },
      ],
    };
    await render([item]);
    expect(wrapper.get('.detail').text()).toContain('1 of 2 reported placements running');
    expect(wrapper.get('.summary').text()).toContain('litellm · Failed');
    expect(wrapper.get('[data-phase="Running"] strong').text()).toBe('1');
    await wrapper.get('[data-view="cluster"]').trigger('click');
    expect(wrapper.get('[data-group="c-west"] .sr-only').text()).toBe('1 Failed');
    expect(wrapper.get('[data-group="c-east"] .sr-only').text()).toBe('1 No report');
  });

  it('does not route a direct app by matching a display name to a different ID', async() => {
    const item = direct();
    item.status = { phase: 'Failed', clusterStatuses: [{ clusterId: 'East', phase: 'Failed' }] };
    await render([item]);
    expect(wrapper.get('.matrix').text()).toContain('Outside requested targets');
    expect(wrapper.get('.matrix').findComponent(RouterLinkStub).exists()).toBe(false);
  });

  it('keeps requested versions separate from missing or deprecated definitions', async() => {
    const item = endpoint('missing', '2.0.0');
    vi.mocked(listBlueprints).mockResolvedValue({ items: [{ ...definition, spec: { ...definition.spec, deprecated: true } }] });
    await render([item, endpoint('deprecated')]);
    expect(wrapper.get('.detail').text()).toContain('Deprecated');
    await wrapper.findAll('.summary')[1].trigger('click');
    expect(wrapper.get('.detail').text()).toContain('Version not found');
    expect(wrapper.get('.matrix').findComponent(RouterLinkStub).exists()).toBe(false);
  });
});

describe('Overview data sources', () => {
  it('never turns a malformed workload response into a zero count', async() => {
    vi.mocked(listAIWorkloads).mockResolvedValueOnce({ items: [{} as AIWorkload] });
    await render();
    expect(wrapper.text()).toContain('Workloads unavailable');
    expect(wrapper.find('.donut').exists()).toBe(false);
    await tick();
    expect(wrapper.get('.donut strong').text()).toBe('1');
  });

  it('distinguishes unavailable data, a successful empty list, and denied access', async() => {
    vi.mocked(listAIWorkloads).mockRejectedValueOnce({ status: 500 });
    await render([]);
    expect(wrapper.text()).toContain('Workloads unavailable');
    expect(wrapper.find('.donut').exists()).toBe(false);
    await tick();
    expect(wrapper.get('.donut strong').text()).toBe('0');
    expect(wrapper.text()).toContain('No workloads have been recorded');
    vi.mocked(listAIWorkloads).mockRejectedValueOnce({ status: 403 });
    await tick();
    expect(wrapper.text()).toContain('Access denied for Workloads');
    expect(wrapper.find('.donut').exists()).toBe(false);
  });

  it('marks a stale snapshot on timeout and clears it immediately on revoked access', async() => {
    await render();
    vi.mocked(listAIWorkloads).mockRejectedValueOnce({ code: 'TIMEOUT', unreachable: true });
    await tick();
    expect(wrapper.get('[role="alert"]').text()).toContain('Showing data from');
    expect(wrapper.get('.summary').text()).toContain('demo');
    expect(wrapper.get('.matrix').findComponent(RouterLinkStub).exists()).toBe(false);
    vi.mocked(listAIWorkloads).mockRejectedValueOnce({ _status: 403 });
    await tick();
    expect(wrapper.text()).toContain('Access denied');
    expect(wrapper.text()).not.toContain('demo');
    expect(wrapper.find('.summary-grid').exists()).toBe(false);
    await tick();
    expect(wrapper.find('[role="alert"]').exists()).toBe(false);
    expect(wrapper.get('.donut strong').text()).toBe('1');
  });

  it('keeps workload data when optional lists fail without claiming the requested version is missing', async() => {
    vi.mocked(listCatalogs).mockRejectedValueOnce({ status: 403 });
    vi.mocked(listBlueprints).mockRejectedValueOnce({ status: 403 });
    vi.mocked(getAllClusters).mockRejectedValueOnce({ response: { status: 403 } });
    vi.mocked(fetchManagedRepos).mockRejectedValueOnce({ status: 500 });
    await render();
    expect(wrapper.text()).toContain('Access denied for Blueprint catalogs');
    expect(wrapper.text()).toContain('Chart repositories unavailable');
    expect(wrapper.get('.summary').text()).toContain('endpoint 1.0.1');
    expect(wrapper.get('.summary').text()).toContain('c-west · vllm · Failed');
    expect(wrapper.text()).not.toContain('Version not found');
    expect(wrapper.get('.matrix').findComponent(RouterLinkStub).exists()).toBe(false);
    expect(wrapper.findAll('.filters select')).toHaveLength(2);
    await tick();
    expect(wrapper.find('[role="alert"]').exists()).toBe(false);
    expect(wrapper.get('.summary').text()).toContain('Inference Endpoint');
    expect(wrapper.findAll('.filters select')).toHaveLength(3);
  });

  it('stops serving counts when disconnected and recovers after a successful probe', async() => {
    vi.mocked(getConnectionError).mockReturnValueOnce(OPERATOR_UNREACHABLE);
    await render();
    expect(wrapper.find('.operator-error-body').exists()).toBe(true);
    expect(listAIWorkloads).not.toHaveBeenCalled();
    expect(wrapper.find('.donut').exists()).toBe(false);
    vi.mocked(recheckOperatorConnection).mockResolvedValueOnce(true);
    await wrapper.get('.btn-retry').trigger('click');
    await flushPromises();
    expect(wrapper.get('.donut strong').text()).toBe('1');
    vi.mocked(listAIWorkloads).mockRejectedValueOnce({ code: OPERATOR_UNREACHABLE, unreachable: true });
    await tick();
    expect(wrapper.find('.operator-error-body').exists()).toBe(true);
    expect(wrapper.find('.donut').exists()).toBe(false);
    vi.mocked(recheckOperatorConnection).mockResolvedValueOnce(true);
    await tick();
    expect(wrapper.get('.donut strong').text()).toBe('1');
  });

  it('pages 1,000 workloads locally, skips overlapping polls and never fetches pods', async() => {
    const items = Array.from({ length: 1000 }, (_, i) => endpoint('demo-' + i));
    await render(items);
    expect(wrapper.get('.donut strong').text()).toBe('1000');
    expect(wrapper.findAll('.summary')).toHaveLength(25);
    await wrapper.findAll('.pagination button')[1].trigger('click');
    expect(wrapper.get('.pagination').text()).toContain('Page 2 of 40');
    expect(listAIWorkloads).toHaveBeenCalledTimes(1);
    let finish = () => {};
    vi.mocked(listAIWorkloads).mockReturnValueOnce(new Promise(resolve => {
      finish = () => resolve({ items: [direct()] });
    }));
    await tick();
    await tick();
    expect(listAIWorkloads).toHaveBeenCalledTimes(2);
    expect(listBlueprints).toHaveBeenCalledTimes(1);
    expect(getAllClusters).toHaveBeenCalledTimes(1);
    expect(listCatalogs).toHaveBeenCalledTimes(1);
    finish();
    await flushPromises();
    expect(wrapper.get('.summary').text()).toContain('direct');
    expect(wrapper.find('.pagination').exists()).toBe(false);
    expect(dispatch).not.toHaveBeenCalled();
    wrapper.unmount();
    await tick();
    expect(listAIWorkloads).toHaveBeenCalledTimes(2);
  });
});

import { describe, expect, it, vi } from 'vitest';
import { AGENT_NAMESPACE, discoverTelemetry } from '../telemetry-discovery';

const ns = AGENT_NAMESPACE;
function service(component: string, port: string, number: number, name = component) {
  const labels = {
    'app.kubernetes.io/name': 'suse-observability-agent',
    'app.kubernetes.io/instance': 'suse-observability-agent',
    'app.kubernetes.io/component': component,
  };
  return {
    metadata: { name, namespace: ns, uid: name + '-uid', labels,
      annotations: { 'ai-factory.suse.com/litellm-metrics-namespaces': 'dev, production' } },
    spec: { type: 'ClusterIP', ports: [{ name: port, port: number }], selector: { ...labels } },
  };
}
function resources() {
  return [
    service('otel-telemetry-gateway', 'otlp-grpc', 4317),
    service('otel-metrics-scraper', 'health', 13133),
    service('otel-target-allocator', 'https', 8443),
  ];
}

function cluster(services = resources(), unavailable = '', denied = '') {
  return { dispatch: vi.fn(async (action: string, { url }: {url: string}) => {
    expect(action).toBe('rancher/request');
    expect(url).toMatch(/^\/k8s\/clusters\/c-west\//);
    expect(url).not.toContain('secrets');
    if (denied && url.includes(denied)) throw new Error('403');
    if (url.endsWith('/monitoring.coreos.com/v1')) return { resources: [{ name: 'servicemonitors' }] };
    if (url.includes('/services?')) return { data: { items: services } };
    if (url.includes('/services/')) return services.find((s) => url.endsWith('/' + s.metadata.name));
    const selected = services.find((s) => decodeURIComponent(url).includes('service-name=' + s.metadata.name + '&'));
    if (!selected) throw new Error('Unexpected request');
    return { items: [{
      metadata: { ownerReferences: [{ kind: 'Service', uid: selected.metadata.uid }] },
      ports: selected.spec.ports,
      endpoints: [{ conditions: { ready: unavailable !== selected.metadata.name }, addresses: ['10.0.0.5'] }],
    }] };
  }) };
}

describe('destination telemetry checks', () => {
  it('checks the Agent selectors, live EndpointSlices and protected namespace without reading a Secret', async () => {
    const store = cluster();
    expect(await discoverTelemetry(store, 'c-west', 'production')).toEqual({
      metrics: 'ready', traces: 'ready', endpoint: 'otel-telemetry-gateway.suse-observability-agent.svc:4317',
    });
    expect((await discoverTelemetry(store, 'c-west', 'prod')).metrics).toBe('confirm');
    expect(store.dispatch.mock.calls.every(([, req]) => !req.url.includes('secrets'))).toBe(true);
  });

  it('refuses a plain HTTP allocator and still accepts a working gateway', async () => {
    const all = resources();
    all[2].spec.ports = [{ name: 'http', port: 8080 }];
    expect(await discoverTelemetry(cluster(all), 'c-west', 'dev')).toMatchObject({ metrics: 'missing', traces: 'ready' });
  });

  it('never guesses between gateways or falls back to an unreachable endpoint', async () => {
    const services = [...resources(), service('otel-telemetry-gateway', 'otlp-grpc', 4317, 'duplicate')];
    expect(await discoverTelemetry(cluster(services), 'c-west', 'dev')).toEqual({ metrics: 'ready', traces: 'ambiguous' });
    expect(await discoverTelemetry(cluster(resources(), 'otel-telemetry-gateway'), 'c-west', 'dev'))
      .toEqual({ metrics: 'ready', traces: 'missing' });
    services[0].spec.type = 'ExternalName';
    expect((await discoverTelemetry(cluster(services), 'c-west', 'dev', ns, 'otel-telemetry-gateway')).traces).toBe('missing');
  });

  it('supports an explicitly named local AI collector without requiring list privileges', async () => {
    const store = cluster([service('custom', 'otlp', 4317, 'ai')], '', '/services?');
    expect(await discoverTelemetry(store, 'c-west', 'dev', ns, 'ai'))
      .toEqual({ metrics: 'unknown', traces: 'ready', endpoint: 'ai.suse-observability-agent.svc:4317' });
  });

  it('isolates permission errors and rejects arbitrary URLs', async () => {
    const store = cluster(resources(), '', '/monitoring.coreos.com/');
    expect(await discoverTelemetry(store, 'c-west', 'dev', ns, 'https://remote.example')).toEqual({ metrics: 'unknown', traces: 'unknown' });
    expect(store.dispatch).not.toHaveBeenCalled();
    expect(await discoverTelemetry(store, 'c-west', 'dev')).toMatchObject({ metrics: 'unknown', traces: 'ready' });
    expect(await discoverTelemetry(cluster(resources(), '', '/endpointslices'), 'c-west', 'dev'))
      .toEqual({ metrics: 'unknown', traces: 'unknown' });
  });
});

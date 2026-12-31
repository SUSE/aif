import { DNS_LABEL_PATTERN, DNS_LABEL_MAX } from '../types/blueprint-types';
import { TIMEOUT_VALUES } from '../utils/constants';
import type { Dispatchable } from '../types/rancher-types';

interface Service {
  metadata: { name: string; namespace: string; uid: string; labels?: Record<string, string>; annotations?: Record<string, string> };
  spec: { type: string; selector?: Record<string, string>; ports: {name: string; port: number; protocol?: string}[] };
}
interface Slice {
  metadata: { ownerReferences?: {uid: string; kind: string}[] };
  ports?: {name: string; port: number}[];
  endpoints?: {conditions?: {ready?: boolean; terminating?: boolean}; addresses?: string[]}[];
}

export interface TelemetryTarget {
  metrics: 'ready' | 'confirm' | 'missing' | 'unknown';
  traces: 'ready' | 'missing' | 'unknown' | 'ambiguous';
  endpoint?: string;
}

export const AGENT_NAMESPACE = 'suse-observability-agent';
const agent = AGENT_NAMESPACE;
const application = 'app.kubernetes.io/';
const selector = application + 'name=' + agent;
export const validName = (name: string) => typeof name === 'string' && name.length <= DNS_LABEL_MAX && DNS_LABEL_PATTERN.test(name);

// Only discover in the Agent namespace. Other namespaces and non-Agent
// Services need an explicit selection, even when their labels match.
export async function discoverTelemetry(
  store: Dispatchable, clusterId: string, workloadNamespace: string, namespace = AGENT_NAMESPACE, gateway = '',
): Promise<TelemetryTarget> {
  const result: TelemetryTarget = { metrics: 'unknown', traces: 'unknown' };
  if (!validName(namespace) || !validName(clusterId) || !validName(workloadNamespace) || (gateway && !validName(gateway))) return result;
  const root = `/k8s/clusters/${ clusterId }`;
  const services = `/api/v1/namespaces/${ namespace }/services`;
  const get = async (path: string) => {
    const res = await store.dispatch('rancher/request', { url: root + path, timeout: TIMEOUT_VALUES.CLUSTER });
    return res?.data ?? res;
  };
  const list = async (path: string, match: string) => {
    const response = await get(`${ path }?labelSelector=${ encodeURIComponent(match) }&limit=100`);
    if (!Array.isArray(response?.items) || response.metadata?.continue) throw new Error('Incomplete discovery');
    return response.items;
  };
  const ready = async (service: Service, portName: string) => {
    if (!service?.metadata.uid || service.metadata.namespace !== namespace || service.spec.type !== 'ClusterIP' ||
        !validName(service.metadata.name) || !Object.keys(service.spec.selector || {}).length ||
        !service.spec.ports.some((p) => p.name === portName && (!p.protocol || p.protocol === 'TCP'))) return false;
    const slices: Slice[] = await list(`/apis/discovery.k8s.io/v1/namespaces/${ namespace }/endpointslices`,
      'kubernetes.io/service-name=' + service.metadata.name);
    return slices.some((slice) =>
      slice.metadata.ownerReferences?.some((ref) => ref.kind === 'Service' && ref.uid === service.metadata.uid) &&
      slice.ports?.some((p) => p.name === portName && p.port > 0) &&
      slice.endpoints?.some((e) => e.conditions?.ready === true && !e.conditions.terminating && e.addresses?.length));
  };

  const discovered: Promise<Service[]> = list(services, selector);
  const find = async (component: string) => (await discovered).filter((s) =>
    s.metadata.labels?.[application + 'name'] === agent &&
    s.metadata.labels[application + 'component'] === component &&
    s.spec.selector?.[application + 'component'] === component &&
    s.spec.selector[application + 'name'] === agent && !!s.metadata.labels[application + 'instance'] &&
    s.spec.selector[application + 'instance'] === s.metadata.labels[application + 'instance']);

  async function checkMetrics() {
    const [scrapers, allocators] = await Promise.all([find('otel-metrics-scraper'), find('otel-target-allocator')]);
    const instance = application + 'instance';
    if (scrapers.length !== 1 || allocators.length !== 1 || !scrapers[0].metadata.labels?.[instance] ||
        scrapers[0].metadata.labels[instance] !== allocators[0].metadata.labels?.[instance]) {
      result.metrics = 'missing';
      return;
    }
    // The HTTPS listener is only rendered for allocator mTLS on Agent 1.7.71.
    // Its presence is a prerequisite, not proof of Secret access.
    const [scrapes, allocates, api] = await Promise.all([
      ready(scrapers[0], 'health'), ready(allocators[0], 'https'), get('/apis/monitoring.coreos.com/v1'),
    ]);
    if (!scrapes || !allocates || !api?.resources?.some((r: {name: string}) => r.name === 'servicemonitors')) {
      result.metrics = 'missing';
      return;
    }
    // Only the administrator can confirm the protected scrape and RBAC.
    // Never enumerate the tenant's Secrets to infer those permissions.
    const approved = allocators[0].metadata.annotations?.['ai-factory.suse.com/litellm-metrics-namespaces'];
    result.metrics = approved?.split(',').some((ns) => ns.trim() === workloadNamespace) ? 'ready' : 'confirm';
  }

  async function checkTraces() {
    const gateways: Service[] = gateway ? [await get(`${ services }/${ gateway }`)] : await find('otel-telemetry-gateway');
    if (gateways.length > 1) {
      result.traces = 'ambiguous';
      return;
    }
    const service = gateways[0];
    const port = service?.spec.ports.find((p) => p.name === 'otlp-grpc' || (gateway && p.name === 'otlp' && p.port === 4317));
    if (!port || (gateway && service.metadata.name !== gateway) || !await ready(service, port.name)) {
      result.traces = 'missing';
      return;
    }
    result.endpoint = `${ service.metadata.name }.${ namespace }.svc:${ port.port }`;
    result.traces = 'ready';
  }

  // A missing permission for one signal must not mask the other signal.
  await Promise.allSettled([checkMetrics(), checkTraces()]);
  return result;
}

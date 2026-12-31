import { cloneDeep, isEqual } from 'lodash';
import type { ComponentValueOverride } from '../types/aiworkload-types';
import { BLUEPRINT_SOURCE_BUNDLED, BLUEPRINT_SOURCE_LABEL, type Blueprint } from '../types/blueprint-types';
import { componentOverride, deepMergeValues, isComponentEnabled } from './blueprint-customize';
import type { TelemetryTarget } from '../services/telemetry-discovery';

const annotation = 'ai-factory.suse.com/telemetry';
const engineChart = 'vllm-stack';
const callbacks = ['detect_prompt_injection', 'prometheus'];
const inferenceMetrics = {
  group: 'inference',
  metrics: [
    'litellm_deployment_total_requests',
    'litellm_deployment_failure_responses',
    'litellm_input_tokens_metric',
    'litellm_output_tokens_metric',
    'litellm_request_total_latency_metric',
  ],
  include_labels: ['requested_model'],
};
const prometheusMetrics = [
  inferenceMetrics,
  {
    group: 'requests',
    metrics: ['litellm_proxy_total_requests_metric'],
    include_labels: ['requested_model', 'status_code'],
  },
  {
    group: 'volume',
    metrics: ['litellm_proxy_failed_requests_metric', 'litellm_total_tokens_metric', 'litellm_spend_metric'],
    include_labels: ['requested_model'],
  },
];

// Lists replace user values in Helm. Only migrate the exact earlier profile
// when the workload already has the Factory scrape switch enabled.
function managedMetrics(config: unknown, existing: boolean): boolean {
  return isEqual(config, prometheusMetrics) || (existing && isEqual(config, [inferenceMetrics]));
}

// v1 accepts just these fields. A catalog annotation must never be a way to
// apply arbitrary Helm values or redirect telemetry to an external address.
const profile = {
  version: 1,
  metrics: {
    [engineChart]: { aifTelemetry: { metrics: true } },
    litellm: {
      proxy_config: {
        litellm_settings: { callbacks, require_auth_for_metrics_endpoint: true, prometheus_metrics_config: prometheusMetrics },
      },
    },
  },
  traces: { [engineChart]: { routerSpec: { otel: { endpoint: '${OTLP_GRPC_ENDPOINT}' } } } },
};

export function supportsTelemetry(bp: Blueprint | null): boolean {
  if (bp?.metadata?.name !== 'suse-inference-endpoint-1-1-0' || bp.spec.version !== '1.1.0' ||
      bp.metadata.labels?.[BLUEPRINT_SOURCE_LABEL] !== BLUEPRINT_SOURCE_BUNDLED ||
      bp.metadata.labels['ai-factory.suse.com/catalog'] !== 'suse-default' || bp.spec.source !== 'SUSE' ||
      bp.spec.components.length !== 2 || bp.spec.components.some((c) => c.targetNamespace || c.releaseName || c.valuesFrom?.length) ||
      !bp.spec.components.some((c) => c.chartName === engineChart && c.chartVersion === '0.1.14' && c.chartRepo === 'application-collection') ||
      !bp.spec.components.some((c) => c.chartName === 'litellm' && c.chartVersion === '1.106.4' && c.chartRepo === 'suse-ai-registry')) return false;
  try {
    return isEqual(JSON.parse(bp.metadata.annotations?.[annotation] || 'null'), profile);
  } catch {
    return false;
  }
}

export interface TelemetryChoice {
  mode: 'auto' | 'off' | 'custom' | 'keep';
  metrics: boolean;
  traces: boolean;
  namespace: string;
  service: string;
  pending: boolean;
  result?: TelemetryTarget;
}

export interface TelemetryPlan {
  metrics: boolean;
  endpoint: string;
  valid: boolean;
  conflict: boolean;
}

export function telemetryPlan(choice: TelemetryChoice, values: ComponentValueOverride[]): TelemetryPlan {
  const vllm = componentOverride(values, engineChart);
  const proxy = componentOverride(values, 'litellm');
  const settings = proxy?.proxy_config?.litellm_settings;
  const current = vllm?.routerSpec?.otel?.endpoint || '';
  const enabled = isComponentEnabled(values, engineChart);
  const router = enabled && vllm?.routerSpec?.enableRouter !== false;
  const both = enabled && isComponentEnabled(values, 'litellm');
  const existing = vllm?.aifTelemetry?.metrics === true;
  const off = { metrics: false, endpoint: '', valid: true, conflict: false };
  if (choice.mode === 'keep') return { ...off, metrics: existing && both, endpoint: router ? current : '' };
  if (choice.mode === 'off') return off;

  const auto = choice.mode === 'auto';
  const target = choice.result;
  const wantMetrics = auto ? target?.metrics === 'ready' && both : choice.metrics;
  const wantTraces = auto ? target?.traces === 'ready' && router : choice.traces;
  const metrics = wantMetrics && both && (target?.metrics === 'ready' || target?.metrics === 'confirm');
  const endpoint = wantTraces && router && target?.traces === 'ready' ? target.endpoint || '' : '';
  // List overrides replace the entire Helm list. Do not clobber customized
  // callbacks, a hand-written monitor, or a separately configured exporter.
  const conflict = !!((auto && ((existing && !metrics) || (current && !endpoint))) ||
    (metrics && (vllm?.extraObjects !== undefined || proxy?.serviceMonitor?.enabled ||
      (settings?.prometheus_metrics_config !== undefined && !managedMetrics(settings.prometheus_metrics_config, existing)) ||
      settings?.require_auth_for_metrics_endpoint === false || proxy?.fullnameOverride || proxy?.nameOverride ||
      (proxy?.service?.port !== undefined && proxy.service.port !== 4000) ||
      (settings?.callbacks !== undefined && !isEqual(settings.callbacks, callbacks) && !isEqual(settings.callbacks, [callbacks[0]])))) ||
    (endpoint && (vllm?.routerSpec?.otel?.secure === true || (auto && current && current !== endpoint))));
  return {
    metrics, endpoint, conflict,
    valid: !conflict && !choice.pending && (auto || ((wantMetrics || wantTraces) && metrics === wantMetrics && !!endpoint === wantTraces)),
  };
}

// Compute a separate delta per destination. Neither the editable draft nor
// another cluster's component values are modified during review.
export function applyTelemetry(values: ComponentValueOverride[], choice: TelemetryChoice): ComponentValueOverride[] {
  if (choice.mode === 'keep') return values;
  const plan = telemetryPlan(choice, values);
  if (!plan.valid) throw new Error('Review the observability settings before installing.');
  const result = cloneDeep(values);
  const vllm = componentOverride(result, engineChart);
  const proxy = componentOverride(result, 'litellm');
  const litellm = proxy?.proxy_config?.litellm_settings;
  if (vllm?.aifTelemetry?.metrics === true && !plan.metrics) {
    delete vllm.aifTelemetry.metrics;
    if (!Object.keys(vllm.aifTelemetry).length) delete vllm.aifTelemetry;
    if (isEqual(litellm?.callbacks, callbacks) &&
        (litellm.prometheus_metrics_config === undefined || managedMetrics(litellm.prometheus_metrics_config, true))) {
      delete litellm.callbacks;
      if (litellm.require_auth_for_metrics_endpoint === true) delete litellm.require_auth_for_metrics_endpoint;
      delete litellm.prometheus_metrics_config;
      if (proxy && !Object.keys(litellm).length) delete proxy.proxy_config.litellm_settings;
      if (proxy && !Object.keys(proxy.proxy_config).length) delete proxy.proxy_config;
    }
  }
  if (!plan.endpoint && vllm?.routerSpec?.otel?.endpoint && choice.mode !== 'auto') {
    delete vllm.routerSpec.otel.endpoint;
    if (!Object.keys(vllm.routerSpec.otel).length) delete vllm.routerSpec.otel;
    if (!Object.keys(vllm.routerSpec).length) delete vllm.routerSpec;
  }
  const merge = (name: string, patch: Record<string, unknown>) => {
    let entry = result.find((o) => o.componentName === name);
    if (!entry) {
      entry = { componentName: name };
      result.push(entry);
    }
    entry.values = deepMergeValues(entry.values || {}, cloneDeep(patch));
  };
  if (plan.metrics) {
    merge(engineChart, profile.metrics[engineChart]);
    merge('litellm', profile.metrics.litellm);
  }
  if (plan.endpoint) merge(engineChart, { routerSpec: { otel: { endpoint: plan.endpoint } } });
  return result.filter((entry) => {
    if (entry.componentName !== engineChart && entry.componentName !== 'litellm') return true;
    if (entry.values && !Object.keys(entry.values).length) delete entry.values;
    return Object.keys(entry).length > 1;
  });
}

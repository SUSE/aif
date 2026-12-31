import { describe, expect, it } from 'vitest';
import type { ComponentValueOverride } from '../../types/aiworkload-types';
import { applyTelemetry, telemetryPlan, type TelemetryChoice } from '../blueprint-telemetry';

const auto: TelemetryChoice = {
  namespace: 'obs', service: '', pending: false, mode: 'auto', traces: false, metrics: false,
  result: { metrics: 'ready', traces: 'ready', endpoint: 'gateway.obs.svc:4317' },
};

describe('Inference Endpoint Helm overrides', () => {
  it('round-trips the managed fields while preserving user values and advanced options', () => {
    const values: ComponentValueOverride[] = [
      { componentName: 'vllm-stack', dependsOn: [], values: { routerSpec: { replicaCount: 2 } } },
      { componentName: 'litellm', values: { proxy_config: { litellm_settings: { drop_params: true } } } },
    ];
    const original = structuredClone(values);
    const enabled = applyTelemetry(values, auto);
    expect(values).toEqual(original);
    expect(enabled[1].values?.proxy_config.litellm_settings.callbacks).toEqual(['detect_prompt_injection', 'prometheus']);
    expect(applyTelemetry(enabled, { ...auto, mode: 'off' })).toEqual(original);
    expect(applyTelemetry(enabled, auto)).toEqual(enabled);
  });

  it('preserves the previous five metrics until explicitly managed and can turn them off', () => {
    const full = applyTelemetry([], auto);
    const previous = structuredClone(full);
    const groups = previous[1].values?.proxy_config.litellm_settings.prometheus_metrics_config;
    groups.splice(1);
    expect(groups[0].metrics).toHaveLength(5);
    expect(applyTelemetry(previous, { ...auto, mode: 'keep' })).toBe(previous);
    expect(applyTelemetry(previous, auto)).toEqual(full);
    expect(groups).toHaveLength(1);
    expect(applyTelemetry(previous, { ...auto, mode: 'off' })).toEqual([]);
    expect(telemetryPlan(auto, [previous[1]]).conflict).toBe(true);
  });

  it('leaves a customized metric list and its authentication intact when removing managed monitors', () => {
    const values = applyTelemetry([], auto);
    const settings = values[1].values?.proxy_config.litellm_settings;
    settings.prometheus_metrics_config[0].metrics.push('custom_metric');
    expect(telemetryPlan(auto, values).conflict).toBe(true);
    expect(applyTelemetry(values, { ...auto, mode: 'off' })).toEqual([values[1]]);
  });

  it('never enables an unconfirmed protected scrape in automatic mode', () => {
    const choice = { ...auto, result: { traces: 'ready' as const, endpoint: auto.result?.endpoint, metrics: 'confirm' as const } };
    expect(applyTelemetry([], choice)).toEqual([
      { componentName: 'vllm-stack', values: { routerSpec: { otel: { endpoint: choice.result.endpoint } } } },
    ]);
  });

  it('requires both components for metrics and an enabled router for traces', () => {
    expect(telemetryPlan(auto, [{ componentName: 'litellm', enabled: false }])).toMatchObject({ metrics: false, endpoint: auto.result?.endpoint });
    expect(telemetryPlan(auto, [{ componentName: 'vllm-stack', enabled: false }])).toMatchObject({ metrics: false, endpoint: '' });
    expect(telemetryPlan(auto, [{ componentName: 'vllm-stack', values: { routerSpec: { enableRouter: false } } }]))
      .toMatchObject({ metrics: true, endpoint: '' });
  });

  it.each([
    { componentName: 'litellm', values: { proxy_config: { litellm_settings: { callbacks: ['custom'] } } } },
    { componentName: 'litellm', values: { proxy_config: { litellm_settings: { prometheus_metrics_config: [] } } } },
    { componentName: 'litellm', values: { proxy_config: { litellm_settings: { require_auth_for_metrics_endpoint: false } } } },
    { componentName: 'litellm', values: { serviceMonitor: { enabled: true } } },
    { componentName: 'vllm-stack', values: { extraObjects: [] } },
    { componentName: 'vllm-stack', values: { routerSpec: { otel: { endpoint: 'manual.obs.svc:4317' } } } },
    { componentName: 'vllm-stack', values: { routerSpec: { otel: { secure: true } } } },
  ])('reports a conflict for custom $componentName settings instead of overwriting them', (override) => {
    expect(telemetryPlan(auto, [override])).toMatchObject({ conflict: true, valid: false });
    expect(() => applyTelemetry([override], auto)).toThrow();
    expect(applyTelemetry([override], { ...auto, mode: 'keep' })).toEqual([override]);
  });
});

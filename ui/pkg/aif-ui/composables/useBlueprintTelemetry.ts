import { computed, ref, watch, type Ref } from 'vue';
import type { ComponentValueOverride } from '../types/aiworkload-types';
import { AGENT_NAMESPACE, discoverTelemetry } from '../services/telemetry-discovery';
import { applyTelemetry, telemetryPlan, type TelemetryChoice } from '../utils/blueprint-telemetry';

// Install creates one CR per target. A pre-existing multi-target CR has a
// single values map, so only offer changes on single-target deployments.
export function useBlueprintTelemetry(
  store: Parameters<typeof discoverTelemetry>[0], supported: Ref<boolean>, reviewing: Ref<boolean>,
  clusters: Ref<string[]>, namespace: Ref<string>, values: Ref<ComponentValueOverride[]>, manage: boolean,
) {
  const choices = ref<Record<string, TelemetryChoice>>({});
  const available = computed(() => supported.value && (!manage || clusters.value.length === 1));
  const initial = (): TelemetryChoice => ({
    mode: manage ? 'keep' : 'auto', namespace: AGENT_NAMESPACE, service: '',
    metrics: false, traces: false, pending: false,
  });

  // Replace the object on every new query or edit. Late responses must not
  // authorize a different namespace, Service, target or set of options.
  async function check(id: string) {
    choices.value[id] = { ...choices.value[id], pending: true, result: undefined };
    const choice = choices.value[id];
    const result = await discoverTelemetry(store, id, namespace.value, choice.namespace, choice.service);
    if (choices.value[id] !== choice) return;
    choice.pending = false;
    choice.result = result;
  }

  function update(id: string, patch: Partial<TelemetryChoice>) {
    const previous = choices.value[id];
    if (patch.mode) {
      choices.value[id] = { ...initial(), mode: patch.mode };
      if (patch.mode === 'auto' || patch.mode === 'custom') void check(id);
    } else if ('namespace' in patch || 'service' in patch) {
      choices.value[id] = { ...previous, ...patch, pending: false, result: undefined, metrics: false, traces: false };
    } else {
      Object.assign(previous, patch);
    }
  }

  watch([available, namespace, clusters, reviewing], ([active, ns, ids, review], [, oldNs]) => {
    const retained = active && ns === oldNs ? choices.value : {};
    choices.value = Object.fromEntries(active ? ids.map((id) => [id, retained[id] || initial()]) : []);
    if (!review) return;
    for (const [id, choice] of Object.entries(choices.value)) {
      if (choice.mode === 'auto' || choice.mode === 'custom') void check(id);
    }
  }, { immediate: true });

  const valid = computed(() => !available.value || clusters.value.every((id) =>
    choices.value[id] && telemetryPlan(choices.value[id], values.value).valid));
  function forTarget(id: string) {
    const overrides = available.value ? applyTelemetry(values.value, choices.value[id]) : values.value;
    return overrides.length ? overrides : undefined;
  }
  return { choices, available, valid, check, update, forTarget };
}

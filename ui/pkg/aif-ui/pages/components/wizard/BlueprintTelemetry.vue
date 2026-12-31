<script setup lang="ts">
import { computed } from 'vue';
import { useT } from '../../../composables/useT';
import type { ComponentValueOverride } from '../../../types/aiworkload-types';
import { telemetryPlan, type TelemetryChoice } from '../../../utils/blueprint-telemetry';
import { validName } from '../../../services/telemetry-discovery';

const props = defineProps<{
  name: string;
  choice: TelemetryChoice;
  values: ComponentValueOverride[];
  manage: boolean;
  disabled: boolean;
}>();
const emit = defineEmits<{
  change: [patch: Partial<TelemetryChoice>];
  check: [];
}>();
const t = useT();
const labels = computed(() => ({
  mode: t('suseai.telemetry.mode', 'Collection mode'),
  destination: t('suseai.telemetry.destination', 'Trace destination'),
  automatic: t('suseai.telemetry.automatic', 'Automatic'),
  custom: t('suseai.telemetry.custom', 'Configure'),
  off: t('suseai.telemetry.off', 'Off'),
  keep: t('suseai.telemetry.keep', 'Keep current settings'),
  rollout: t('suseai.telemetry.rollout', 'Changing collection settings can restart the router or LiteLLM pods. Verify telemetry after the rollout.'),
  metrics: t('suseai.telemetry.metrics', 'vLLM and LiteLLM metrics'),
  traces: t('suseai.telemetry.traces', 'vLLM router traces'),
  on: t('suseai.telemetry.on', 'Enabled'),
  checking: t('suseai.telemetry.checking', 'Checking…'),
  confirm: t('suseai.telemetry.confirm', 'Confirm protected scraping'),
  missing: t('suseai.telemetry.missing', 'Unavailable'),
  unknown: t('suseai.telemetry.unknown', 'Could not verify'),
  ambiguous: t('suseai.telemetry.ambiguous', 'Choose a gateway'),
  ready: t('suseai.telemetry.ready', 'Available'),
  check: t('suseai.telemetry.check', 'Check again'),
  namespace: t('suseai.telemetry.namespace', 'Integration namespace'),
  service: t('suseai.telemetry.service', 'OTLP service (optional)'),
  defaultService: t('suseai.telemetry.defaultService', 'Detect Agent gateway'),
  local: t('suseai.telemetry.local', 'Router traces use OTLP/gRPC without TLS. Use only a trusted network.'),
  scraper: t('suseai.telemetry.scraper', 'Metrics require ServiceMonitor support, an Agent scraper with allocator mTLS and access to litellm-metrics in the workload namespace.'),
  ack: t('suseai.telemetry.ack', 'I verified protected LiteLLM scraping for this namespace.'),
  conflict: t('suseai.telemetry.conflict', 'These settings conflict with your component values. Review callbacks, monitors and router settings in Configuration, or choose Off.'),
  invalid: t('suseai.telemetry.invalid', 'Check the integration and select at least one available signal, or choose Off.'),
  skipped: t('suseai.telemetry.skipped', 'No signal could be enabled automatically. Configure an integration or continue without observability.'),
  disabled: t('suseai.telemetry.disabled', 'Factory will disable the managed monitors and router export. Independent scrapers may still collect data.'),
  manual: t('suseai.telemetry.manual', 'Each signal requires its corresponding components to be enabled.'),
  network: t('suseai.telemetry.network', 'Check resource access and the integration namespace, or continue with observability off.'),
}));
const plan = computed(() => telemetryPlan(props.choice, props.values));
const custom = computed(() => props.choice.mode === 'custom');
const metricsAvailable = computed(() => ['ready', 'confirm'].includes(props.choice.result?.metrics || ''));
const canCheck = computed(() => !props.choice.pending && validName(props.choice.namespace) &&
  (!props.choice.service || validName(props.choice.service)));

function enabled(signal: 'metrics' | 'traces') {
  return plan.value.valid && (signal === 'metrics' ? plan.value.metrics : !!plan.value.endpoint);
}

function status(signal: 'metrics' | 'traces') {
  if (props.choice.pending) return labels.value.checking;
  if (enabled(signal)) return labels.value.on;
  const state = props.choice.result?.[signal];
  return state ? labels.value[state] : labels.value.off;
}
</script>

<template>
  <fieldset
    class="target-telemetry"
    :disabled="disabled"
  >
    <legend>{{ name }}</legend>
    <div class="mode">
      <label>
        {{ labels.mode }}
        <select
          :value="choice.mode"
          @change="emit('change', { mode: ($event.target as HTMLSelectElement).value as TelemetryChoice['mode'] })"
        >
          <option
            v-if="manage"
            value="keep"
          >{{ labels.keep }}</option>
          <option value="auto">{{ labels.automatic }}</option>
          <option value="custom">{{ labels.custom }}</option>
          <option value="off">{{ labels.off }}</option>
        </select>
      </label>
      <template v-if="custom">
        <label>
          {{ labels.namespace }}
          <input
            type="text"
            :value="choice.namespace"
            maxlength="63"
            @input="emit('change', { namespace: ($event.target as HTMLInputElement).value.trim() })"
          >
        </label>
        <label>
          {{ labels.service }}
          <input
            type="text"
            :value="choice.service"
            maxlength="63"
            :placeholder="labels.defaultService"
            @input="emit('change', { service: ($event.target as HTMLInputElement).value.trim() })"
          >
        </label>
      </template>
      <button
        v-if="custom || choice.mode === 'auto'"
        type="button"
        class="btn role-secondary"
        :disabled="!canCheck"
        @click="emit('check')"
      >
        {{ labels.check }}
      </button>
    </div>
    <div
      v-if="choice.mode !== 'off'"
      class="signals"
      aria-live="polite"
    >
      <label
        v-for="signal in (['metrics', 'traces'] as const)"
        :key="signal"
      >
        <input
          v-if="custom"
          type="checkbox"
          :checked="choice[signal]"
          :disabled="choice.pending || (signal === 'metrics' ? !metricsAvailable : choice.result?.traces !== 'ready')"
          @change="emit('change', { [signal]: ($event.target as HTMLInputElement).checked })"
        >
        {{ labels[signal] }}
        <strong :class="{ enabled: enabled(signal) }">{{ status(signal) }}</strong>
        <span v-if="custom && signal === 'metrics' && choice.result?.metrics === 'confirm'">{{ labels.ack }}</span>
      </label>
    </div>
    <p v-if="manage && choice.mode !== 'keep'">
      {{ labels.rollout }}
    </p>
    <p v-if="choice.mode === 'off'">
      {{ labels.disabled }}
    </p>
    <template v-else-if="!choice.pending">
      <p v-if="plan.endpoint || choice.result?.endpoint">
        {{ labels.destination }} <code>{{ plan.endpoint || choice.result?.endpoint }}</code>
      </p>
      <p v-if="custom || plan.endpoint">
        {{ labels.local }}
      </p>
      <p v-if="custom || choice.result?.metrics === 'confirm'">
        {{ labels.scraper }}
      </p>
      <p
        v-if="plan.conflict"
        role="alert"
      >
        {{ labels.conflict }}
      </p>
      <p
        v-else-if="!plan.valid"
        role="alert"
      >
        {{ labels.invalid }} {{ labels.manual }}
      </p>
      <p v-else-if="choice.mode === 'auto' && !plan.metrics && !plan.endpoint">
        {{ labels.skipped }}
      </p>
      <p v-if="choice.result?.metrics === 'unknown' || choice.result?.traces === 'unknown'">
        {{ labels.network }}
      </p>
    </template>
  </fieldset>
</template>

<style scoped>
.target-telemetry { min-width: 0; margin: 14px 0; padding: 16px; border: 1px solid var(--border); border-radius: 5px; }
legend { font-weight: 600; padding: 0 6px; }
.mode { display: flex; gap: 12px 20px; align-items: flex-end; flex-wrap: wrap; }
.mode label { display: grid; gap: 4px; min-width: 0; }
.mode select, .mode input { height: 36px; padding: 6px 10px; max-width: 100%; border: 1px solid var(--border); border-radius: 4px; background: var(--body-bg); color: var(--body-text); }
.signals {
  display: grid; grid-template-columns: repeat(auto-fit, minmax(min(100%, 295px), 1fr));
  gap: 12px 24px; border-top: 1px solid var(--border); margin: 16px 0 12px; padding-top: 14px;
}
.signals label { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
strong { display: inline-flex; align-items: center; gap: 6px; font-weight: 600; }
strong::before { content: ''; width: 9px; height: 9px; border-radius: 50%; background: var(--muted); }
strong.enabled::before { background: var(--success); }
.signals span { display: block; flex-basis: 100%; font-size: 13px; }
code { overflow-wrap: anywhere; white-space: normal; }
p { margin: 6px 0 0; font-size: 13px; }
[role="alert"] { color: var(--error); }
</style>

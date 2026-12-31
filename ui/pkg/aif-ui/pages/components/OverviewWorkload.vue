<script lang="ts" setup>
import { computed } from 'vue';
import { useT } from '../../composables/useT';
import { appLink, namespaceLink } from '../../utils/rancher-links';
import type { OverviewRow, Phase, Target } from '../../utils/overview';

const props = defineProps<{
  row: OverviewRow;
  selectedCluster: string;
  clusterNames: Map<string, string>;
  phaseNames: Record<Phase, string>;
  expanded: boolean;
  canLink: boolean;
  definitionsAvailable: boolean;
}>();
defineEmits<{ toggle: [] }>();

const t = useT();
const workload = computed(() => props.row.workload);
const source = computed(() => workload.value.spec.source);
const app = computed(() => source.value.sourceType === 'App' ? source.value.app : undefined);
const certified = computed(() => workload.value.status?.deployedSource);
const operation = computed(() => workload.value.status?.activeOperation);
const name = computed(() => workload.value.metadata.name);
const displayName = computed(() => workload.value.spec.displayName || name.value);
const selected = computed(() => props.row.targets.find(target => target.id === props.selectedCluster));

function clusterName(id: string) {
  return props.clusterNames.get(id) || id;
}

const issue = computed(() => {
  const { row } = props;
  if (row.issue) {
    const cell = row.issue;
    return `${clusterName(cell.clusterId)} · ${cell.componentName} · ${props.phaseNames[cell.phase]}`;
  }
  if (operation.value?.state === 'Failed') return operation.value.reason || `${operation.value.type} · ${props.phaseNames.Failed}`;
  if (row.ready) return row.ready.reason || row.ready.message;
  if (row.behind) return t('suseai.pages.overview.behind', 'Waiting for the requested generation');
  const first = row.targets[0];
  if (!first) return t('suseai.pages.overview.noTargetReport', 'No target report');
  if (first.phase !== 'Running' || row.targets.length === 1) {
    return `${clusterName(first.id)} · ${props.phaseNames[first.phase]}`;
  }
  return t('suseai.pages.overview.runningTargets', '{count} targets running', { count: String(row.targets.length) });
});

// A reported Fleet name may differ from the requested management ID. Only
// navigate when the requested ID also resolves in the user's Rancher list.
function link(target: Target, component?: string) {
  if (!props.canLink || !target.requested || !props.clusterNames.has(target.id) || props.row.behind) return '';
  const ns = workload.value.spec.targetNamespace;
  if (app.value && ns && app.value.release) {
    if (target.phase === 'Unreported' && props.row.targets.some(t => !t.requested)) return '';
    return appLink(target.id, ns, app.value.release);
  }
  const definition = props.row.blueprint?.spec.components.find(c => c.chartName === component);
  if (!definition || !props.definitionsAvailable) return '';
  const namespace = definition.targetNamespace || ns;
  return namespace ? namespaceLink(target.id, namespace) : '';
}

const details = computed(() => {
  const targets = [...props.row.targets];
  if (selected.value) targets.sort((a, b) => Number(b === selected.value) - Number(a === selected.value));
  return targets.map(target => ({
    ...target,
    appUrl: app.value && link(target),
    components: props.row.components.map(name => {
      const cell = target.cells.get(name);
      return { name, cell, phase: cell?.phase || 'Unreported' as const, url: cell && link(target, name) };
    }),
  }));
});
</script>

<template>
  <article class="workload">
    <button
      class="summary"
      type="button"
      :aria-expanded="expanded"
      :aria-controls="expanded ? 'overview-' + row.key : undefined"
      @click="$emit('toggle')"
    >
      <i
        class="icon"
        :class="expanded ? 'icon-chevron-down' : 'icon-chevron-right'"
        aria-hidden="true"
      />
      <span>
        <strong>{{ displayName }}</strong>
        <small>{{ workload.metadata.namespace }}{{ displayName !== name ? '/' + name : '' }}</small>
      </span>
      <span v-if="app">{{ app.chartName }} · {{ t('suseai.pages.overview.app', 'Direct app') }}</span>
      <span v-else>
        {{ row.blueprint?.spec.displayName || source.blueprint?.name || '—' }} {{ source.blueprint?.version }}
      </span>
      <b class="phase">
        <i
          aria-hidden="true"
          :style="{ background: `var(--phase-${row.phase})` }"
        />
        {{ phaseNames[row.phase] }}
      </b>
      <span class="note">
        <template v-if="selected && row.issue?.clusterId !== selected.id">
          {{ clusterName(selected.id) }} · {{ phaseNames[selected.phase] }}
          <small v-if="row.issue || row.ready">{{ issue }}</small>
        </template>
        <template v-else>{{ issue }}</template>
      </span>
    </button>
    <div
      v-if="expanded"
      :id="'overview-' + row.key"
      class="detail"
    >
      <p v-if="source.blueprint">
        {{ t('suseai.pages.overview.requested', 'Requested') }} <strong>{{ source.blueprint.version }}</strong>
        <span v-if="row.blueprint?.spec.deprecated"> ({{ t('suseai.pages.overview.deprecated', 'Deprecated') }})</span>
        <span v-else-if="definitionsAvailable && !row.blueprint"> ({{ t('suseai.pages.overview.missingVersion', 'Version not found') }})</span>
        <template v-if="certified?.version">
          · {{ t('suseai.pages.overview.certified', 'Last certified') }} <strong>{{ certified.version }}</strong>
        </template>
        <template v-else>
          · {{ t('suseai.pages.overview.uncertified', 'No certified version reported') }}
        </template>
        <time
          v-if="certified?.certifiedAt"
          :datetime="certified.certifiedAt"
        > ({{ new Date(certified.certifiedAt).toLocaleString() }})</time>
        <template v-if="row.reported">
          · {{ t('suseai.pages.overview.placements', '{running} of {total} reported placements running', { running: String(row.running), total: String(row.reported) }) }}
        </template>
        <template v-else>
          · {{ t('suseai.pages.overview.noCells', 'No component reports') }}
        </template>
      </p>
      <p v-else-if="app">
        {{ t('suseai.pages.overview.app', 'Direct app') }} · {{ app.chartName }} {{ app.chartVersion }} · {{ app.release }}
      </p>
      <p v-if="source.blueprint && workload.spec.deployStrategy === 'FleetBundle' && row.phase === 'Running' && !certified?.version">
        {{ t('suseai.pages.overview.checkFleet', 'Check the release in Fleet for configuration drift.') }}
      </p>
      <p v-if="row.behind">
        {{ t('suseai.pages.overview.behind', 'Waiting for the requested generation') }}
      </p>
      <p v-if="row.ready">
        {{ row.ready.reason }} {{ row.ready.message }}
      </p>
      <p v-if="operation">
        {{ t('suseai.pages.overview.operation', 'Latest operation') }} · {{ operation.type }} · {{ operation.state }} {{ operation.reason }}
      </p>
      <p v-if="!details.length">
        {{ t('suseai.pages.overview.noTargetReport', 'No target report') }}
      </p>
      <div
        v-else
        class="matrix"
        tabindex="0"
        role="region"
        :aria-label="t('suseai.pages.overview.matrix', 'Deployment targets for {name}', { name })"
      >
        <table>
          <thead>
            <tr>
              <th scope="col">
                {{ t('suseai.instances.cluster', 'Cluster') }}
              </th>
              <th
                v-for="component in row.components"
                :key="component"
                scope="col"
              >
                {{ component }}
              </th>
              <th
                v-if="!row.components.length"
                scope="col"
              >
                {{ t('suseai.instances.status', 'Status') }}
              </th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="target in details"
              :key="target.id"
              :class="{ selected: selectedCluster === target.id }"
            >
              <th scope="row">
                {{ clusterName(target.id) }}
                <small v-if="!target.requested">{{ t('suseai.pages.overview.unmatched', 'Outside requested targets') }}</small>
                <small v-if="row.components.length">{{ phaseNames[target.phase] }}</small>
                <small v-if="target.message">{{ target.message }}</small>
                <router-link
                  v-if="target.appUrl"
                  :to="target.appUrl"
                >
                  {{ t('suseai.pages.overview.openRelease', 'Open release') }}
                </router-link>
              </th>
              <td
                v-if="!row.components.length"
                :class="{ flagged: target.phase !== 'Running' }"
              >
                {{ phaseNames[target.phase] }}
              </td>
              <td
                v-for="component in target.components"
                :key="component.name"
                :class="{ flagged: component.phase === 'Pending' || component.phase === 'Failed' }"
              >
                <span class="phase">
                  <i
                    aria-hidden="true"
                    :style="{ background: `var(--phase-${component.phase})` }"
                  />
                  {{ phaseNames[component.phase] }}
                </span>
                <small v-if="component.cell?.releaseName">
                  {{ t('suseai.pages.workloads.detail.releaseName', 'Release Name') }} · {{ component.cell.releaseName }}
                </small>
                <small v-if="component.cell?.message">{{ component.cell.message }}</small>
                <router-link
                  v-if="component.url"
                  :to="component.url"
                >
                  {{ t('suseai.pages.overview.openNamespace', 'Open namespace') }}
                </router-link>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>
  </article>
</template>

<style lang="scss" scoped>
.workload {
  border-top: 1px solid var(--border);
  overflow-wrap: anywhere;
  small { display: block; font-size: 13px; font-weight: normal; color: var(--body-text); }
}
.summary {
  display: grid;
  grid-template-columns: 18px 1.1fr 1.25fr minmax(105px, .8fr) 1.45fr;
  align-items: center;
  width: 100%;
  gap: 12px;
  padding: 14px 9px;
  font: inherit;
  background: transparent;
  text-align: left;
  border: 0;
  color: var(--body-text);
  cursor: pointer;
  &:hover, &[aria-expanded=true] { background: var(--sortable-table-hover-bg); }
  strong { color: var(--active, var(--body-text)); }
}
.phase {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  font-weight: 600;
  i { width: 10px; height: 10px; border-radius: 50%; flex: none; }
}
.detail {
  border-left: 3px solid var(--primary);
  background: var(--sortable-table-hover-bg);
  padding: 6px 20px 18px 36px;
  p { margin: 4px 0 10px; }
}
.matrix {
  overflow: auto;
  table { width: 100%; border-collapse: collapse; }
  th, td { text-align: left; min-width: 135px; padding: 8px 14px; border-bottom: 1px solid var(--border); vertical-align: top; }
  tbody { background: var(--body-bg); }
  tr.selected th { box-shadow: inset 3px 0 var(--primary); }
  td.flagged { background: var(--warning-banner-bg); }
  a { text-decoration: underline; color: var(--active, var(--body-text)); display: block; width: fit-content; padding-top: 4px; }
}
@media (max-width: 720px) {
  .summary {
    grid-template-columns: 16px 1fr auto;
    gap: 6px;
    span { grid-column: 2 / 4; }
    span:first-of-type { grid-column: 2; }
    b { grid-area: 1 / 3; }
  }
  .detail { padding: 10px; }
  .matrix th, .matrix td { padding: 6px; min-width: 112px; }
}
</style>

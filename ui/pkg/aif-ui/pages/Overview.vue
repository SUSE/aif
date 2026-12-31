<script lang="ts" setup>
import { computed, getCurrentInstance, nextTick, ref, watch } from 'vue';
import { Banner } from '@components/Banner';
import { RcButton } from '@components/RcButton';
import Loading from '@shell/components/Loading';
import OperatorErrorBanner from '../components/OperatorErrorBanner.vue';
import { useOverviewData } from '../composables/useOverviewData';
import { useT } from '../composables/useT';
import { PAGE_TYPES, PRODUCT } from '../config/suseai';
import type { Dispatchable } from '../types/rancher-types';
import { overviewCatalogs, overviewRows, phases, rolloutGroups, type GroupBy, type Phase } from '../utils/overview';
import OverviewWorkload from './components/OverviewWorkload.vue';
import RepositoryHealthBanner from './components/RepositoryHealthBanner.vue';

const vm = getCurrentInstance()?.proxy as unknown as { $store: Dispatchable; $route: { params: { cluster?: string } } };
const t = useT();
const { workloads, blueprints, catalogs, clusters, repositories, busy, operatorError, refresh } = useOverviewData(vm.$store);
const phase = ref<Phase | ''>('');
const view = ref<GroupBy>('blueprint');
const selected = ref('');
const namespace = ref('');
const source = ref('');
const catalog = ref('');
const page = ref(1);
const pageSize = 25;
const expanded = ref<string>();
const legend = ref<HTMLElement>();

const phaseNames = computed<Record<Phase, string>>(() => ({
  Running: t('suseai.pages.overview.running', 'Running'),
  Degraded: t('suseai.pages.overview.degraded', 'Degraded'),
  Failed: t('suseai.pages.overview.failed', 'Failed'),
  Pending: t('suseai.pages.overview.pending', 'Pending'),
  Unknown: t('suseai.pages.overview.unknown', 'Unknown'),
  Unreported: t('suseai.pages.overview.unreported', 'No report'),
}));

const sources = computed(() => [
  { name: t('suseai.pages.overview.workloads', 'Workloads'), ...workloads.value },
  { name: t('suseai.pages.overview.blueprints', 'Blueprints'), ...blueprints.value },
  { name: t('suseai.pages.overview.catalogs', 'Blueprint catalogs'), ...catalogs.value },
  { name: t('suseai.pages.overview.clusters', 'Cluster names'), ...clusters.value },
  { name: t('suseai.pages.overview.repos', 'Chart repositories'), ...repositories.value },
]);
const warnings = computed(() => sources.value.filter(s => s.error).map(s => {
  if (s.error === 'denied') return t('suseai.pages.overview.denied', 'Access denied for {name}.', { name: s.name });
  if (s.readAt) return t('suseai.pages.overview.stale', '{name} could not be refreshed. Showing data from {time}.', {
    name: s.name, time: s.readAt.toLocaleString(),
  });
  return t('suseai.pages.overview.unavailable', '{name} unavailable.', { name: s.name });
}));

const clusterNames = computed(() => new Map(clusters.value.items.map(c => [c.id, c.name && c.name !== c.id ? `${c.name} (${c.id})` : c.id])));
const rows = computed(() => overviewRows(workloads.value.items, blueprints.value.items));
const namespaces = computed(() => [...new Set(rows.value.map(row => row.workload.metadata.namespace))].sort());
const catalogOptions = computed(() => catalogs.value.readAt ? overviewCatalogs(catalogs.value.items, blueprints.value.items,
  t('suseai.pages.overview.bundled', 'SUSE Blueprints (built-in)')) : []);
const activeCatalog = computed(() => catalogOptions.value.find(c => c.id === catalog.value));
const scoped = computed(() => rows.value.filter(({ workload: w }) =>
  (!namespace.value || namespace.value === w.metadata.namespace) &&
  (!source.value || source.value === w.spec.source.sourceType) &&
  (!activeCatalog.value || activeCatalog.value.families.has(w.spec.source.blueprint?.name || ''))));

const distribution = computed(() => {
  const counts = new Map<Phase, number>();
  for (const row of scoped.value) counts.set(row.phase, (counts.get(row.phase) || 0) + 1);
  return phases.filter(p => p !== 'Unreported' || counts.has(p) || phase.value === p)
    .map(p => ({ phase: p, count: counts.get(p) || 0 }));
});
const donut = computed(() => {
  if (!scoped.value.length) return 'var(--border)';
  let offset = 0;
  const segments = distribution.value.filter(d => d.count).map(d => {
    const start = offset;
    offset += d.count * 100 / scoped.value.length;
    return `var(--phase-${d.phase}) ${start}% ${offset}%`;
  });
  return `conic-gradient(${segments.join(', ')})`;
});

const groups = computed(() => rolloutGroups(scoped.value, view.value, clusterNames.value).map(g => ({
  ...g, description: phases.filter(p => g.counts.has(p)).map(p => `${g.counts.get(p)} ${phaseNames.value[p]}`).join(', '),
})));
const activeGroup = computed(() => groups.value.find(g => g.key === selected.value));
const filtered = computed(() => scoped.value.filter(row => {
  if (phase.value && row.phase !== phase.value) return false;
  if (!selected.value) return true;
  if (view.value === 'blueprint') return row.blueprintKey === selected.value;
  return row.targets.some(target => target.id === selected.value);
}));
const context = computed(() => [
  phase.value && t('suseai.pages.overview.phaseFilter', 'Workload phase {phase}', { phase: phaseNames.value[phase.value] }),
  activeGroup.value?.name || selected.value, namespace.value,
  source.value === 'App' ? t('suseai.pages.overview.app', 'Direct app') : source.value && t('suseai.pages.overview.blueprint', 'Blueprint'),
  activeCatalog.value?.name,
].filter(Boolean).join(' · '));
const pages = computed(() => Math.max(1, Math.ceil(filtered.value.length / pageSize)));
const visible = computed(() => filtered.value.slice((page.value - 1) * pageSize, page.value * pageSize));

// Preserve an inspector through polling, but never transfer it to a recreated workload.
watch(visible, items => {
  if (expanded.value === undefined && items.length) {
    expanded.value = (items.find(row => row.issue && row.targets.length > 1) || items[0]).key;
  }
  if (page.value > pages.value) page.value = pages.value;
});
watch([phase, selected, namespace, source, catalog], () => {
  page.value = 1;
  expanded.value = '';
});
watch(catalogOptions, () => {
  if (!activeCatalog.value) catalog.value = '';
});
watch(workloads, s => {
  if (s.error === 'denied') reset(false);
});

function changeView(groupBy: GroupBy) {
  if (view.value !== groupBy) selected.value = '';
  view.value = groupBy;
}

function reset(focus = true) {
  phase.value = '';
  selected.value = namespace.value = source.value = catalog.value = '';
  if (focus) nextTick(() => legend.value?.querySelector('button')?.focus());
}

function location(pageType: string) {
  return { name: `c-cluster-${PRODUCT}-${pageType}`, params: { cluster: vm.$route.params.cluster || '_' } };
}
</script>

<template>
  <main class="main-layout">
    <div class="outlet overview">
      <header class="heading">
        <div>
          <h1>{{ t('suseai.pages.overview.title', 'Overview') }}</h1>
          <p>{{ t('suseai.pages.overview.subtitle', 'AI Factory reports deployment status. Check application health and telemetry delivery separately.') }}</p>
        </div>
        <RcButton
          type="button"
          variant="secondary"
          :disabled="busy"
          :aria-busy="busy"
          @click="refresh()"
        >
          <i
            class="icon icon-refresh"
            aria-hidden="true"
          />
          {{ t('suseai.apps.refresh', 'Refresh') }}
        </RcButton>
      </header>

      <OperatorErrorBanner
        v-if="operatorError"
        role="alert"
        :operator-error="operatorError"
        @retry="refresh()"
      />
      <template v-else>
        <Banner
          v-if="warnings.length"
          role="alert"
          :color="workloads.readAt ? 'warning' : 'error'"
        >
          <div
            v-for="warning in warnings"
            :key="warning"
          >
            {{ warning }}
          </div>
        </Banner>
        <RepositoryHealthBanner :repositories="repositories.items" />
        <Loading v-if="busy && !workloads.readAt && !workloads.error" />
        <template v-if="workloads.readAt">
          <div class="summary-grid">
            <section class="panel">
              <h2>{{ t('suseai.pages.overview.byPhase', 'Workloads by phase') }}</h2>
              <div class="distribution">
                <div
                  class="donut"
                  :style="{ background: donut }"
                >
                  <div>
                    <strong>{{ scoped.length }}</strong>
                    {{ t('suseai.pages.overview.workloads', 'Workloads') }}
                  </div>
                </div>
                <div
                  ref="legend"
                  class="legend"
                >
                  <button
                    v-for="d in distribution"
                    :key="d.phase"
                    class="choice"
                    type="button"
                    :aria-pressed="phase === d.phase"
                    :data-phase="d.phase"
                    @click="phase = phase === d.phase ? '' : d.phase"
                  >
                    <span>
                      <i
                        class="pin"
                        :style="{ background: `var(--phase-${d.phase})` }"
                        aria-hidden="true"
                      />
                      {{ phaseNames[d.phase] }}
                    </span>
                    <strong>{{ d.count }}</strong>
                  </button>
                </div>
              </div>
            </section>

            <section class="panel">
              <div class="heading">
                <h2>{{ view === 'blueprint' ? t('suseai.pages.overview.rollouts', 'Blueprint rollouts') : t('suseai.pages.overview.targets', 'Deployment targets') }}</h2>
                <div class="switch">
                  <button
                    type="button"
                    class="choice"
                    data-view="blueprint"
                    :aria-pressed="view === 'blueprint'"
                    @click="changeView('blueprint')"
                  >
                    {{ t('suseai.pages.overview.blueprint', 'Blueprint') }}
                  </button>
                  <button
                    type="button"
                    class="choice"
                    data-view="cluster"
                    :aria-pressed="view === 'cluster'"
                    @click="changeView('cluster')"
                  >
                    {{ t('suseai.instances.cluster', 'Cluster') }}
                  </button>
                </div>
              </div>
              <p>
                {{ view === 'blueprint' ? t('suseai.pages.overview.rolloutHint', 'Running / total by requested version · Excludes direct apps')
                  : t('suseai.pages.overview.targetHint', 'Running / total per cluster · Includes direct apps') }}
              </p>
              <div
                v-if="groups.length"
                class="groups"
              >
                <button
                  v-for="group in groups"
                  :key="group.key"
                  type="button"
                  class="choice group"
                  :title="group.description"
                  :data-group="group.key"
                  :aria-pressed="selected === group.key"
                  @click="selected = selected === group.key ? '' : group.key"
                >
                  <span>{{ group.name }}</span>
                  <span
                    class="rail"
                    aria-hidden="true"
                  >
                    <span
                      v-for="p in phases"
                      v-show="group.counts.has(p)"
                      :key="p"
                      :style="{ flex: group.counts.get(p), background: `var(--phase-${p})` }"
                    />
                  </span>
                  <strong>{{ group.counts.get('Running') || 0 }} / {{ group.total }}</strong>
                  <span class="sr-only">{{ group.description }}</span>
                </button>
              </div>
              <p
                v-else
                class="empty"
              >
                {{ view === 'blueprint' ? t('suseai.pages.overview.noBlueprints', 'No requested blueprint versions in this selection.')
                  : t('suseai.pages.overview.noTargets', 'No deployment targets in this selection.') }}
              </p>
            </section>
          </div>

          <section class="panel">
            <div class="heading">
              <div>
                <h2>{{ context ? t('suseai.pages.overview.filtered', 'Filtered workloads') : t('suseai.pages.overview.workloads', 'Workloads') }}</h2>
                <p role="status">
                  {{ t('suseai.pages.overview.count', '{visible} of {total} workloads', { visible: String(filtered.length), total: String(rows.length) }) }}
                  · {{ context || t('suseai.pages.overview.inspect', 'Select a row to inspect its deployment targets') }}
                  <template v-if="view === 'cluster' && selected">
                    · {{ t('suseai.pages.overview.overall', 'Badges show the overall workload phase') }}
                  </template>
                </p>
              </div>
              <RcButton
                v-if="context"
                type="button"
                variant="link"
                data-testid="clear-filters"
                @click="reset()"
              >
                {{ t('suseai.pages.overview.clear', 'Clear filters') }}
              </RcButton>
            </div>
            <details
              v-if="rows.length"
              class="more"
            >
              <summary>{{ t('suseai.pages.overview.filters', 'More filters') }}</summary>
              <div class="filters">
                <label>
                  {{ t('suseai.instances.namespace', 'Namespace') }}
                  <select v-model="namespace">
                    <option value="">{{ t('suseai.pages.overview.allNamespaces', 'All namespaces') }}</option>
                    <option
                      v-for="ns in namespaces"
                      :key="ns"
                    >{{ ns }}</option>
                  </select>
                </label>
                <label>
                  {{ t('suseai.pages.workloads.detail.sourceType', 'Source Type') }}
                  <select v-model="source">
                    <option value="">{{ t('suseai.pages.overview.allSources', 'All sources') }}</option>
                    <option value="Blueprint">{{ t('suseai.pages.overview.blueprint', 'Blueprint') }}</option>
                    <option value="App">{{ t('suseai.pages.overview.app', 'Direct app') }}</option>
                  </select>
                </label>
                <label v-if="catalogOptions.length">
                  {{ t('suseai.pages.overview.catalogs', 'Blueprint catalogs') }}
                  <select v-model="catalog">
                    <option value="">{{ t('suseai.pages.blueprints.catalog.all', 'All catalogs') }}</option>
                    <option
                      v-for="opt in catalogOptions"
                      :key="opt.id"
                      :value="opt.id"
                    >{{ opt.name }}</option>
                  </select>
                </label>
              </div>
            </details>
            <OverviewWorkload
              v-for="row in visible"
              :key="row.key"
              :row="row"
              :cluster-names="clusterNames"
              :selected-cluster="view === 'cluster' ? selected : ''"
              :phase-names="phaseNames"
              :definitions-available="!!blueprints.readAt && !blueprints.error"
              :can-link="!workloads.error && !clusters.error"
              :expanded="expanded === row.key"
              @toggle="expanded = expanded === row.key ? '' : row.key"
            />
            <p
              v-if="!visible.length"
              class="empty"
            >
              {{ rows.length ? t('suseai.pages.overview.noMatch', 'No workloads match these filters.') : t('suseai.pages.overview.empty', 'No workloads have been recorded.') }}
            </p>
            <div
              v-if="pages > 1"
              class="pagination"
            >
              <RcButton
                type="button"
                variant="secondary"
                size="small"
                :disabled="page === 1"
                @click="page--"
              >
                {{ t('suseai.pages.overview.previous', 'Previous') }}
              </RcButton>
              <span role="status">{{ t('suseai.pages.overview.page', 'Page {current} of {pages}', { current: String(page), pages: String(pages) }) }}</span>
              <RcButton
                type="button"
                variant="secondary"
                size="small"
                :disabled="page === pages"
                @click="page++"
              >
                {{ t('suseai.pages.overview.next', 'Next') }}
              </RcButton>
            </div>
          </section>

          <footer class="heading">
            <details class="more">
              <summary>{{ t('suseai.pages.overview.lastRead', 'Workloads read at {time}', { time: workloads.readAt.toLocaleTimeString() }) }}</summary>
              <div
                v-for="item in sources"
                :key="item.name"
              >
                {{ item.name }} · {{ item.readAt?.toLocaleString() || '—' }}
              </div>
            </details>
            <nav :aria-label="t('suseai.pages.overview.actions', 'Quick actions')">
              <router-link :to="location(PAGE_TYPES.APPS)">{{ t('suseai.apps.title', 'Apps') }}</router-link>
              <router-link :to="location(PAGE_TYPES.BLUEPRINTS)">{{ t('suseai.pages.overview.blueprints', 'Blueprints') }}</router-link>
              <router-link :to="location(PAGE_TYPES.WORKLOADS)">{{ t('suseai.pages.overview.workloads', 'Workloads') }}</router-link>
            </nav>
          </footer>
        </template>
      </template>
    </div>
  </main>
</template>

<style lang="scss" scoped>
.overview {
  --phase-Running: var(--success);
  --phase-Degraded: var(--warning);
  --phase-Failed: var(--error);
  --phase-Pending: var(--info);
  --phase-Unknown: var(--muted);
  --phase-Unreported: var(--border);

  min-width: 0;
  font-variant-numeric: tabular-nums;
  color: var(--body-text);

  h1, h2, p { margin: 0; }
  h2 { font-size: 18px; font-weight: 600; }
  p, footer { color: var(--link-text-secondary, var(--body-text)); font-size: 14px; }
  p { margin-top: 4px; }
  :deep(:focus-visible) { outline: 3px solid var(--active, var(--primary)); outline-offset: 2px; }
}

header { margin-bottom: 20px; }
footer { margin: 14px 0; }
.heading, nav, .filters, .pagination {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 12px;
}
.heading { justify-content: space-between; overflow-wrap: anywhere; }
nav a { text-decoration: underline; }
.summary-grid {
  display: grid;
  grid-template-columns: minmax(360px, .9fr) 1.25fr;
  gap: 18px;
  margin: 16px 0 18px;
}
.panel {
  min-width: 0;
  background: var(--body-bg);
  border: 1px solid var(--border);
  border-radius: var(--border-radius, 8px);
  padding: 18px 22px;
}
.distribution {
  display: flex;
  align-items: center;
  justify-content: space-around;
  gap: 18px;
  margin-top: 12px;
}
.donut {
  width: 154px;
  aspect-ratio: 1;
  flex-shrink: 0;
  border-radius: 50%;
  display: grid;
  place-items: center;
  > div {
    display: grid;
    place-content: center;
    background: var(--body-bg);
    border-radius: 50%;
    width: 76%;
    aspect-ratio: 1;
    font-size: 14px;
    text-align: center;
  }
  strong { font-size: 32px; line-height: 1.2; }
}
.legend { flex: 1; max-width: 260px; }
.choice {
  display: flex;
  justify-content: space-between;
  align-items: center;
  min-height: 34px;
  padding: 5px 9px;
  text-align: left;
  gap: 8px;
  width: 100%;
  border: 1px solid transparent;
  border-radius: 5px;
  background: transparent;
  color: var(--body-text);
  cursor: pointer;
  font: inherit;
  overflow-wrap: anywhere;
  &:hover { background: var(--sortable-table-hover-bg); }
  &[aria-pressed=true] {
    background: var(--category-active);
    border-color: var(--active, currentColor);
    font-weight: 600;
  }
}
.pin { display: inline-block; width: 10px; height: 10px; border-radius: 50%; margin-right: 6px; }
.switch {
  display: flex;
  .choice { width: auto; border-color: var(--border); padding-inline: 12px; }
  .choice[aria-pressed=true] { border-color: var(--active, currentColor); }
  :first-child { border-radius: 5px 0 0 5px; }
  :last-child { border-radius: 0 5px 5px 0; }
}
.groups { margin: 8px -10px 0; max-height: 220px; overflow: auto; padding: 6px; }
.group {
  display: grid;
  grid-template-columns: minmax(0, 1.2fr) 1fr minmax(52px, auto);
  gap: 14px;
  padding-block: 10px;
  strong { white-space: nowrap; text-align: right; }
}
.rail { display: flex; gap: 2px; height: 12px; overflow: hidden; border-radius: 3px; }
.more {
  margin: 8px 0 12px;
  summary { width: fit-content; cursor: pointer; min-height: 24px; }
}
.filters {
  margin-top: 8px;
  label { min-width: 0; }
  select { display: block; margin-top: 4px; width: 100%; max-width: 260px; }
}
.empty { padding: 20px 0; }
.pagination { justify-content: flex-end; margin-top: 12px; }

@media (max-width: 1050px) {
  .summary-grid { grid-template-columns: 1fr; }
}
@media (max-width: 680px) {
  .panel { padding: 14px 12px; }
  .distribution { gap: 8px; flex-wrap: wrap; }
  .donut {
    width: 112px;
    > div { font-size: 12px; }
    strong { font-size: 24px; }
  }
  .legend { min-width: 130px; }
  .group { grid-template-columns: 1fr 24% auto; gap: 8px; }
}
</style>

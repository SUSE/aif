import type {
  AIWorkload, AIWorkloadComponentStatus, AIWorkloadPhase,
} from '../types/aiworkload-types';
import { BLUEPRINT_SOURCE_BUNDLED, BLUEPRINT_SOURCE_LABEL, type Blueprint } from '../types/blueprint-types';
import { CATALOG_DEFAULT_NAME, type BlueprintCatalog } from '../types/catalog-types';
import { blueprintFamily } from './blueprint-api';
import { isComponentEnabled } from './blueprint-customize';
import { catalogDisplayName, familiesInCatalog } from './catalog-api';

// Unknown is a reported workload phase. A missing observation must stay distinct.
export type Phase = AIWorkloadPhase | 'Unreported';
export const phases: Phase[] = ['Running', 'Degraded', 'Failed', 'Pending', 'Unknown', 'Unreported'];
export type GroupBy = 'blueprint' | 'cluster';
const priority: Record<Phase, number> = { Failed: 0, Degraded: 1, Pending: 2, Unknown: 3, Unreported: 4, Running: 5 };

export interface Target {
  id: string;
  requested: boolean;
  phase: Phase;
  message?: string;
  cells: Map<string, AIWorkloadComponentStatus>;
}

export interface OverviewRow {
  key: string;
  workload: AIWorkload;
  phase: Phase;
  blueprint?: Blueprint;
  blueprintKey?: string;
  components: string[];
  targets: Target[];
  issue?: AIWorkloadComponentStatus;
  ready?: { reason?: string; message?: string };
  behind: boolean;
  reported: number;
  running: number;
}

export interface RolloutGroup {
  key: string;
  name: string;
  counts: Map<Phase, number>;
  total: number;
}

function reportedPhase(phase?: AIWorkloadPhase): Phase {
  return phase && phases.includes(phase) ? phase : 'Unreported';
}

function workloadRow(workload: AIWorkload, key: string, definitions: Map<string, Blueprint>): OverviewRow {
  const { metadata, spec, status } = workload;
  const source = spec.source.sourceType === 'Blueprint' ? spec.source.blueprint : undefined;
  const blueprintKey = source && `${source.name}@${source.version}`;
  const blueprint = blueprintKey ? definitions.get(blueprintKey) : undefined;
  const components = new Set(blueprint?.spec.components
    .filter(c => isComponentEnabled(spec.componentValues, c.chartName))
    .map(c => c.chartName));
  const requested = new Set(spec.targetClusters);
  const targets = new Map<string, Target>();

  function target(id: string): Target {
    const existing = targets.get(id);
    if (existing) return existing;
    const row: Target = { id, requested: requested.has(id), phase: 'Unreported', cells: new Map() };
    targets.set(id, row);
    return row;
  }

  requested.forEach(target);
  for (const report of status?.clusterStatuses || []) {
    if (!report.clusterId) continue;
    const row = target(report.clusterId);
    const phase = reportedPhase(report.phase);
    if (row.phase !== 'Unreported' && (phase === 'Unreported' || priority[row.phase] < priority[phase])) continue;
    row.phase = phase;
    row.message = report.message;
  }

  // A rollout can still report components removed from the requested version.
  // Keep them visible and never manufacture observations from the blueprint.
  for (const cell of status?.componentStatuses || []) {
    if (!cell.clusterId || !cell.componentName) continue;
    components.add(cell.componentName);
    const cells = target(cell.clusterId).cells;
    if (reportedPhase(cell.phase) === 'Unreported') continue;
    const prior = cells.get(cell.componentName);
    if (!prior || priority[cell.phase] < priority[prior.phase]) cells.set(cell.componentName, cell);
  }

  let issue: AIWorkloadComponentStatus | undefined;
  let running = 0;
  let reported = 0;
  for (const row of targets.values()) {
    let worst: Phase = 'Running';
    for (const cell of row.cells.values()) {
      reported++;
      if (cell.phase === 'Running') running++;
      else if (!issue || priority[cell.phase] < priority[issue.phase]) issue = cell;
      if (priority[cell.phase] < priority[worst]) worst = cell.phase;
    }
    // A partial matrix can expose a wait or failure, but a few Running
    // cells cannot establish a complete target rollout.
    if (worst !== 'Running' && priority[worst] < priority[row.phase]) {
      row.phase = worst;
    } else if (row.phase === 'Unreported' && blueprint && row.cells.size && row.cells.size === components.size) {
      row.phase = worst;
    }
  }
  const ready = status?.conditions?.find(c => c?.type === 'Ready' && c.status === 'False' &&
    (!c.observedGeneration || !metadata.generation || c.observedGeneration === metadata.generation));
  const behind = !!metadata.generation && typeof status?.observedGeneration === 'number' && status.observedGeneration < metadata.generation;

  return {
    workload, key, blueprintKey, blueprint, phase: reportedPhase(status?.phase),
    components: [...components], issue, ready, behind, reported, running,
    targets: [...targets.values()].sort((a, b) => priority[a.phase] - priority[b.phase] || a.id.localeCompare(b.id)),
  };
}

function triage(row: OverviewRow) {
  const target = row.targets[0]?.phase;
  if (row.workload.status?.activeOperation?.state === 'Failed' || target === 'Failed') return priority.Failed;
  if (row.ready || row.behind || target === 'Pending' || row.workload.status?.activeOperation?.state === 'InProgress') {
    return Math.min(priority[row.phase], priority.Pending);
  }
  return priority[row.phase];
}

export function overviewRows(workloads: AIWorkload[], blueprints: Blueprint[]): OverviewRow[] {
  const definitions = new Map(blueprints.map(bp => [`${blueprintFamily(bp)}@${bp.spec.version}`, bp]));
  const rows = new Map<string, OverviewRow>();
  for (const workload of workloads) {
    const { uid, namespace, name } = workload.metadata;
    const key = uid || `${namespace}/${name}`;
    rows.set(key, workloadRow(workload, key, definitions));
  }
  return [...rows.values()].sort((a, b) => triage(a) - triage(b) ||
    a.workload.metadata.name.localeCompare(b.workload.metadata.name) || a.key.localeCompare(b.key));
}

export function rolloutGroups(rows: OverviewRow[], by: GroupBy, clusterNames: Map<string, string>): RolloutGroup[] {
  const groups = new Map<string, RolloutGroup>();
  function add(key: string, name: string, phase: Phase) {
    const group = groups.get(key) || { key, name, counts: new Map<Phase, number>(), total: 0 };
    group.total++;
    group.counts.set(phase, (group.counts.get(phase) || 0) + 1);
    groups.set(key, group);
  }
  for (const row of rows) {
    if (by === 'cluster') {
      for (const target of row.targets) add(target.id, clusterNames.get(target.id) || target.id, target.phase);
    } else {
      const ref = row.workload.spec.source.blueprint;
      if (ref && row.blueprintKey) {
        add(row.blueprintKey, `${row.blueprint?.spec.displayName || ref.name} · ${ref.version}`, row.phase);
      }
    }
  }
  return [...groups.values()].sort((a, b) => b.total - a.total || a.name.localeCompare(b.name));
}

export function overviewCatalogs(catalogs: BlueprintCatalog[], blueprints: Blueprint[], defaultName: string) {
  const options = catalogs.map(c => ({ id: c.metadata.name, name: catalogDisplayName(c), families: familiesInCatalog(c) }));
  if (!options.some(c => c.id === CATALOG_DEFAULT_NAME)) {
    const families = new Set(blueprints.filter(bp => bp.metadata.labels?.[BLUEPRINT_SOURCE_LABEL] === BLUEPRINT_SOURCE_BUNDLED).map(blueprintFamily));
    if (families.size) options.unshift({ id: CATALOG_DEFAULT_NAME, name: defaultName, families });
  }
  return options;
}

import { onMounted, onUnmounted, ref, shallowRef } from 'vue';
import { fetchManagedRepos } from '../services/app-collection';
import { getAllClusters } from '../services/rancher-apps';
import type { Dispatchable } from '../types/rancher-types';
import { listBlueprints } from '../utils/blueprint-api';
import { listCatalogs } from '../utils/catalog-api';
import { listAIWorkloads } from '../utils/operator-api';
import {
  OPERATOR_UNREACHABLE, checkOperatorConnection, getConnectionError, isOperatorUnreachable, recheckOperatorConnection,
} from '../utils/operator-config';
import { rancherHttpStatus } from '../utils/rancher-request';

interface Snapshot<T> {
  items: T[];
  readAt?: Date;
  error?: 'denied' | 'unavailable' | 'stale';
}

// Each source can fail independently. Only a successful list can establish zero.
function source<T>(load: () => Promise<T[]>, valid = (item: T) => !!item) {
  const snapshot = shallowRef<Snapshot<T>>({ items: [] });

  async function read() {
    try {
      const items = await load();
      if (!Array.isArray(items) || !items.every(valid)) throw new Error('Invalid list response');
      snapshot.value = { items, readAt: new Date() };
    } catch (error) {
      const status = rancherHttpStatus(error);
      if (status === 401 || status === 403) {
        snapshot.value = { items: [], error: 'denied' };
      } else if (snapshot.value.readAt) {
        snapshot.value = { ...snapshot.value, error: 'stale' };
      } else {
        snapshot.value = { items: [], error: 'unavailable' };
      }
      return error;
    }
  }

  return { snapshot, read };
}

export function useOverviewData(store: Dispatchable) {
  const workloads = source(async() => (await listAIWorkloads()).items, w => !!w?.metadata?.name && !!w.spec?.source);
  const blueprints = source(async() => (await listBlueprints()).items, bp => !!bp?.metadata?.name && Array.isArray(bp.spec?.components));
  const catalogs = source(async() => (await listCatalogs()).items, c => !!c?.metadata?.name && !!c.spec);
  const clusters = source(() => getAllClusters(store));
  const repositories = source(() => fetchManagedRepos(store));
  const operatorError = ref<string | null>(null);
  const busy = ref(false);
  let timer: ReturnType<typeof setInterval>;
  let metadataDue = 0;

  async function refresh(manual = true) {
    if (busy.value) return;
    busy.value = true;
    try {
      if (operatorError.value) {
        if (!await recheckOperatorConnection()) return;
        metadataDue = 0;
      } else {
        await checkOperatorConnection(manual);
        operatorError.value = getConnectionError();
        if (operatorError.value) return;
      }
      const metadata = [blueprints, catalogs, clusters];
      const full = manual || Date.now() >= metadataDue;
      if (full) metadataDue = Date.now() + 60_000;
      const reads = metadata.filter(s => full || s.snapshot.value.error).map(s => s.read());
      reads.push(repositories.read());

      const error = await workloads.read();
      const timeout = (error as { code?: string } | undefined)?.code === 'TIMEOUT';
      operatorError.value = isOperatorUnreachable(error) && !(timeout && workloads.snapshot.value.readAt)
        ? OPERATOR_UNREACHABLE : null;

      await Promise.all(reads);
    } catch {
      operatorError.value = OPERATOR_UNREACHABLE;
    } finally {
      busy.value = false;
    }
  }

  onMounted(() => {
    void refresh(false);
    timer = setInterval(() => void refresh(false), 10_000);
  });
  onUnmounted(() => clearInterval(timer));

  return {
    workloads: workloads.snapshot, blueprints: blueprints.snapshot, catalogs: catalogs.snapshot,
    clusters: clusters.snapshot, repositories: repositories.snapshot, busy, operatorError, refresh,
  };
}

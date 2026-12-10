import { useCallback, useEffect } from 'react';
import { create } from 'zustand';
import i18n from '@/i18n';
import { apiClient } from '@/services/api';
import type { AuthFileItem } from '@/types';
import { classifyQuotaFiles } from '@/features/quota/logic';
import { buildTimelineLanes, type TimelineLane } from '@/features/quota/quotaTimelineModel';
import type { QuotaProviderType } from '@/features/quota/providers/types';
import { ANTIGRAVITY_CONFIG } from '@/features/quota/providers/antigravity/data';
import { CLAUDE_CONFIG } from '@/features/quota/providers/claude/data';
import { CODEX_CONFIG } from '@/features/quota/providers/codex/data';
import { COPILOT_CONFIG } from '@/features/quota/providers/copilot/data';
import { DEVIN_CONFIG } from '@/features/quota/providers/devin/data';
import { KIMI_CONFIG } from '@/features/quota/providers/kimi/data';
import { META_CONFIG } from '@/features/quota/providers/meta/data';
import { PLUGIN_CONFIG } from '@/features/quota/providers/plugin/data';
import { XAI_CONFIG } from '@/features/quota/providers/xai/data';
import { getQuotaCacheKey } from '@/utils/quota/identity';
import { QUOTA_TAB_ORDER } from '@/features/quota/constants';
import { useCredentials } from '~/lib/credentials';
import { maskEmail } from '~/lib/format';
import { connectionRevision, errorMessage } from '~/lib/resource';
import { buildKiroLane, isKiroFile, parseKiroLimits } from './kiro';
import { DAY_MS, appendSample, type Account, type History } from './model';

/** Vendored quota providers plus the ones this panel reads itself. */
export type QuotaType = QuotaProviderType | 'kiro';
export type Lane = Omit<TimelineLane, 'provider'> & { provider: QuotaType };

/** Provider order of the Quota tabs and cards. */
export const QUOTA_TYPES: readonly QuotaType[] = [...QUOTA_TAB_ORDER, 'kiro'];

interface Fetcher {
  fetchQuota: (file: AuthFileItem, t: typeof i18n.t) => Promise<unknown>;
  buildSuccessState: (data: unknown) => unknown;
}

/** The original dashboard's per-provider quota readers, minus their React bodies. */
const FETCHERS = {
  antigravity: ANTIGRAVITY_CONFIG,
  claude: CLAUDE_CONFIG,
  codex: CODEX_CONFIG,
  copilot: COPILOT_CONFIG,
  devin: DEVIN_CONFIG,
  kimi: KIMI_CONFIG,
  meta: META_CONFIG,
  plugin: PLUGIN_CONFIG,
  xai: XAI_CONFIG,
} as unknown as Record<QuotaProviderType, Fetcher>;

export type QuotaEntry =
  | { key: string; file: AuthFileItem; type: QuotaType; status: 'idle' | 'loading' }
  | { key: string; file: AuthFileItem; type: QuotaType; status: 'error'; error: string }
  | {
      key: string;
      file: AuthFileItem;
      type: QuotaType;
      status: 'success';
      lanes: Lane[];
      fetchedAt: number;
    };

const HISTORY_KEY = 'prox-quota-history-v1';
const HISTORY_KEEP_MS = 21 * DAY_MS;
const AUTO_REFRESH_MS = 5 * 60_000;
const CONCURRENCY = 4;

const readHistory = (): History => {
  try {
    return JSON.parse(localStorage.getItem(HISTORY_KEY) ?? '{}') as History;
  } catch {
    return {};
  }
};

interface QuotaStore {
  /** Connection the results were read on; results from an earlier login are dropped. */
  revision: number;
  results: Record<string, QuotaEntry>;
  history: History;
  loading: boolean;
  set: (entry: QuotaEntry) => void;
  record: (lanes: Lane[], at: number) => void;
  setLoading: (loading: boolean) => void;
}

const useStore = create<QuotaStore>((set) => ({
  revision: connectionRevision(),
  results: {},
  history: readHistory(),
  loading: false,
  set: (entry) => set((st) => ({ results: { ...st.results, [entry.key]: entry } })),
  record: (lanes, at) =>
    set((st) => {
      const history = { ...st.history };
      for (const lane of lanes) {
        if (lane.remaining === null) continue;
        history[lane.name] = appendSample(history[lane.name] ?? [], { t: at, r: lane.remaining }, HISTORY_KEEP_MS);
      }
      try {
        localStorage.setItem(HISTORY_KEY, JSON.stringify(history));
      } catch {
        /* storage full or disabled: history stays in memory */
      }
      return { history };
    }),
  setLoading: (loading) => set({ loading }),
}));

async function fetchLanes(key: string, file: AuthFileItem, type: QuotaType, now: number): Promise<Lane[]> {
  const displayName = file.email || file.name;
  if (type === 'kiro') {
    const raw = await apiClient.get<unknown>('/credentials/kiro-limits', { params: { name: file.name } });
    return [buildKiroLane(key, displayName, parseKiroLimits(raw), now)];
  }
  const fetcher = FETCHERS[type];
  const state = fetcher.buildSuccessState(await fetcher.fetchQuota(file, i18n.t.bind(i18n)));
  return buildTimelineLanes({
    name: key,
    displayName,
    provider: type,
    quota: state as { status?: string },
    maxPeriodHours: 24 * 14,
  });
}

/** Start a new connection with no results, so another server's quota never shows. */
function syncRevision() {
  const current = connectionRevision();
  if (useStore.getState().revision !== current) useStore.setState({ revision: current, results: {}, loading: false });
}

async function fetchOne(key: string, file: AuthFileItem, type: QuotaType, startedOn = connectionRevision()) {
  if (startedOn !== connectionRevision()) return;
  syncRevision();
  const store = {
    ...useStore.getState(),
    set: (entry: QuotaEntry) => startedOn === connectionRevision() && useStore.getState().set(entry),
    record: (lanes: Lane[], at: number) =>
      startedOn === connectionRevision() && useStore.getState().record(lanes, at),
  };
  store.set({ key, file, type, status: 'loading' });
  try {
    const fetchedAt = Date.now();
    const lanes = await fetchLanes(key, file, type, fetchedAt);
    store.set({ key, file, type, status: 'success', lanes, fetchedAt });
    store.record(lanes, fetchedAt);
  } catch (error) {
    store.set({ key, file, type, status: 'error', error: errorMessage(error) });
  }
}

async function fetchAll(targets: { key: string; file: AuthFileItem; type: QuotaType }[]) {
  syncRevision();
  // The batch belongs to the connection it was queued on; it stops when that changes.
  const startedOn = connectionRevision();
  const store = useStore.getState();
  if (store.loading) return;
  store.setLoading(true);
  try {
    const queue = [...targets];
    await Promise.all(
      Array.from({ length: Math.min(CONCURRENCY, queue.length) }, async () => {
        for (let next = queue.shift(); next && startedOn === connectionRevision(); next = queue.shift())
          await fetchOne(next.key, next.file, next.type, startedOn);
      })
    );
  } finally {
    store.setLoading(false);
  }
}

export interface QuotaView {
  entries: QuotaEntry[];
  history: History;
  loading: boolean;
  credentialsError: string | null;
  refreshAll: () => void;
  refreshOne: (key: string) => void;
}

/** Quota for every quota-capable credential, fetched once per session and every 5 minutes. */
export function useQuota(): QuotaView {
  const credentials = useCredentials();
  const storeResults = useStore((st) => st.results);
  const storeRevision = useStore((st) => st.revision);
  const results = storeRevision === connectionRevision() ? storeResults : {};
  const history = useStore((st) => st.history);
  const loading = useStore((st) => st.loading);

  const active = (credentials.data ?? []).filter((f) => !f.disabled);
  const kiro = active.filter(isKiroFile);
  const targets = [
    ...classifyQuotaFiles(active.filter((f) => !isKiroFile(f))),
    ...kiro.map((file) => ({ file, type: 'kiro' as const })),
  ].map(({ file, type }) => ({ key: getQuotaCacheKey(file), file, type }));
  const targetKey = targets.map((t) => t.key).join('|');

  const refreshAll = useCallback(() => void fetchAll(targets), [targetKey]);
  const refreshOne = useCallback(
    (key: string) => {
      const target = targets.find((t) => t.key === key);
      if (target) void fetchOne(target.key, target.file, target.type);
    },
    [targetKey]
  );

  useEffect(() => {
    if (targets.length === 0) return;
    syncRevision();
    const results = useStore.getState().results;
    const missing = targets.filter((t) => !results[t.key]);
    if (missing.length) void fetchAll(missing);
    const timer = window.setInterval(refreshAll, AUTO_REFRESH_MS);
    window.addEventListener('prox:refresh', refreshAll);
    return () => {
      window.clearInterval(timer);
      window.removeEventListener('prox:refresh', refreshAll);
    };
  }, [targetKey]);

  const entries = targets.map(
    (t): QuotaEntry => {
      const hit = results[t.key];
      return hit ? { ...hit, file: t.file } : { ...t, status: 'idle' };
    }
  );
  return { entries, history, loading, credentialsError: credentials.error, refreshAll, refreshOne };
}

/** The credential's note, else its email or file name, masked unless `showEmails`. */
export function entryLabel(entry: QuotaEntry, showEmails: boolean): string {
  const note = typeof entry.file.note === 'string' ? entry.file.note.trim() : '';
  if (note) return note;
  const raw = entry.file.email || entry.file.name;
  return showEmails ? raw : maskEmail(raw);
}

/** One pool account per timeline lane (Antigravity splits a credential into model groups). */
export function entryAccounts(entry: QuotaEntry, label: string): Account[] {
  if (entry.status !== 'success') {
    return [{ id: entry.key, label, weight: 1, remaining: null, resetAtMs: null, periodHours: null }];
  }
  return entry.lanes.map((lane) => ({
    id: lane.name,
    label: lane.groupName ? `${label} · ${lane.groupName}` : label,
    weight: 1,
    remaining: lane.remaining,
    resetAtMs: lane.anchorMs,
    periodHours: lane.periodHours,
  }));
}

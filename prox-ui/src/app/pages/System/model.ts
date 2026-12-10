import { apiKeysApi, versionApi } from '@/services/api';
import { useAuthStore, useConfigStore } from '@/stores';
import { normalizeApiBase } from '@/utils/connection';
import { createResource } from '~/lib/resource';

export interface ModelGroup {
  owner: string;
  models: string[];
}

/** `owned_by` from /v1/models → provider icon key and display name. */
const OWNERS: Record<string, { icon: string; label: string }> = {
  anthropic: { icon: 'claude', label: 'Anthropic' },
  openai: { icon: 'openai', label: 'OpenAI' },
  antigravity: { icon: 'antigravity', label: 'Antigravity' },
  google: { icon: 'gemini', label: 'Google' },
  cognition: { icon: 'devin', label: 'Cognition' },
  devin: { icon: 'devin', label: 'Devin' },
  moonshot: { icon: 'kimi', label: 'Moonshot' },
  xai: { icon: 'xai', label: 'xAI' },
  meta: { icon: 'meta', label: 'Meta' },
  github: { icon: 'copilot', label: 'GitHub' },
  qwen: { icon: 'qwen', label: 'Qwen' },
};

export const ownerMeta = (owner: string) =>
  OWNERS[owner.toLowerCase()] ?? {
    icon: owner,
    label: owner ? owner.charAt(0).toUpperCase() + owner.slice(1) : 'Other',
  };

/** /v1/models needs a client API key, not the management key. */
async function clientApiKey(): Promise<string | undefined> {
  const keys = useConfigStore.getState().config?.apiKeys ?? (await apiKeysApi.list());
  return keys.find((key) => key.trim())?.trim();
}

export const useModels = createResource<ModelGroup[]>(async () => {
  const base = normalizeApiBase(useAuthStore.getState().apiBase);
  const key = await clientApiKey();
  const response = await fetch(`${base}/v1/models`, {
    headers: key ? { Authorization: `Bearer ${key}` } : undefined,
  });
  if (!response.ok) throw new Error(`/v1/models returned ${response.status}`);
  const body = (await response.json()) as {
    data?: { id?: unknown; owned_by?: unknown }[];
  };
  const groups = new Map<string, Set<string>>();
  for (const model of body.data ?? []) {
    if (typeof model.id !== 'string') continue;
    const owner = typeof model.owned_by === 'string' ? model.owned_by : '';
    if (!groups.has(owner)) groups.set(owner, new Set());
    groups.get(owner)!.add(model.id);
  }
  return [...groups]
    .map(([owner, ids]) => ({ owner, models: [...ids].sort() }))
    .sort((a, b) => b.models.length - a.models.length || a.owner.localeCompare(b.owner));
});

export const useLatestVersion = createResource(async () => {
  const data = await versionApi.checkLatest();
  const latest = data['latest-version'] ?? data.latest_version ?? data.latest;
  return typeof latest === 'string' ? latest : null;
});

/** Compares the numeric x.y.z core, so a fork suffix like "-prox.1" counts as that release. */
export function compareVersions(a: string, b: string): number | null {
  const parse = (v: string) =>
    v
      .match(/(\d+)\.(\d+)(?:\.(\d+))?/)
      ?.slice(1)
      .map((n) => Number(n ?? 0));
  const x = parse(a);
  const y = parse(b);
  if (!x || !y) return null;
  for (let i = 0; i < 3; i++) if (x[i] !== y[i]) return x[i] - y[i];
  return 0;
}

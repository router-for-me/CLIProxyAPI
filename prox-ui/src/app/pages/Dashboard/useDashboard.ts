import { useEffect, useMemo } from 'react';
import { apiKeyUsageApi } from '@/services/api';
import { useAuthStore, useConfigStore, useModelsStore } from '@/stores';
import type { AuthFileItem, Config } from '@/types';
import {
  mergeRecentRequestBucketGroups,
  normalizeRecentRequestUsageEntry,
  type ApiKeyUsageResponse,
  type RecentRequestBucket,
} from '@/utils/recentRequests';
import { useCredentials } from '~/lib/credentials';
import { connectionRevision, createResource } from '~/lib/resource';

/** The backend keeps 20 buckets of 10 minutes per credential. */
export const BUCKET_MINUTES = 10;

/** Only a server without the usage route (404/405) means "no API-key traffic"; other failures surface. */
const isUnsupportedRoute = (error: unknown) => {
  const status = (error as { status?: unknown } | null)?.status;
  return status === 404 || status === 405;
};

const useApiKeyUsage = createResource<ApiKeyUsageResponse>(async () => {
  try {
    return await apiKeyUsageApi.getUsage();
  } catch (error) {
    if (isUnsupportedRoute(error)) return {};
    throw error;
  }
});

export interface ProviderTraffic {
  id: string;
  success: number;
  failed: number;
}

export interface Traffic {
  buckets: RecentRequestBucket[];
  success: number;
  failed: number;
  providers: ProviderTraffic[];
}

export const providerOf = (file: AuthFileItem) => {
  const id = String(file.type ?? file.provider ?? '').trim().toLowerCase();
  return id && id !== 'empty' ? id : 'unknown';
};

/** Provider → number of configured API keys. */
function providerKeyCounts(config: Config): Record<string, number> {
  return {
    gemini: config.geminiApiKeys?.length ?? 0,
    interactions: config.interactionsApiKeys?.length ?? 0,
    codex: config.codexApiKeys?.length ?? 0,
    meta: config.metaApiKeys?.length ?? 0,
    xai: config.xaiApiKeys?.length ?? 0,
    claude: config.claudeApiKeys?.length ?? 0,
    vertex: config.vertexApiKeys?.length ?? 0,
    openai: config.openaiCompatibility?.reduce((sum, p) => sum + p.apiKeyEntries.length, 0) ?? 0,
  };
}

/**
 * Traffic comes from two disjoint sources: API keys inlined in the config (usage endpoint)
 * and auth files. Plugin credentials can appear in both, so API-key auth files already
 * counted by the usage endpoint are skipped.
 */
function buildTraffic(usage: ApiKeyUsageResponse, files: AuthFileItem[]): Traffic {
  const groups: RecentRequestBucket[][] = [];
  const byProvider = new Map<string, ProviderTraffic>();
  const seenKeys = new Set<string>();
  const add = (id: string, success: number, failed: number) => {
    const row = byProvider.get(id) ?? { id, success: 0, failed: 0 };
    row.success += success;
    row.failed += failed;
    byProvider.set(id, row);
  };

  for (const [provider, entries] of Object.entries(usage ?? {})) {
    if (!entries || typeof entries !== 'object') continue;
    for (const [compositeKey, raw] of Object.entries(entries)) {
      const key = compositeKey.slice(compositeKey.indexOf('|') + 1).trim();
      if (compositeKey.includes('|') && key) seenKeys.add(key);
      const entry = normalizeRecentRequestUsageEntry(raw);
      add(provider.trim().toLowerCase(), entry.success, entry.failed);
      if (entry.recentRequests.length) groups.push(entry.recentRequests);
    }
  }

  for (const file of files) {
    const accountType = String(file.account_type ?? '').trim().toLowerCase();
    const account = String(file.account ?? '').trim();
    if (accountType === 'api_key' && account && seenKeys.has(account)) continue;
    const buckets = file.recentRequests ?? [];
    add(providerOf(file), file.successCount ?? 0, file.failureCount ?? 0);
    if (buckets.length) groups.push(buckets);
  }

  const buckets = mergeRecentRequestBucketGroups(groups);
  return {
    buckets,
    success: buckets.reduce((sum, b) => sum + b.success, 0),
    failed: buckets.reduce((sum, b) => sum + b.failed, 0),
    providers: [...byProvider.values()].sort((a, b) => b.success + b.failed - (a.success + a.failed)),
  };
}

export function useDashboard() {
  const credentials = useCredentials();
  const usage = useApiKeyUsage();
  const apiBase = useAuthStore((st) => st.apiBase);
  const config = useConfigStore((st) => st.config);
  const models = useModelsStore((st) => st.models);
  const modelsLoading = useModelsStore((st) => st.loading);
  const modelsError = useModelsStore((st) => st.error);

  useEffect(() => {
    const load = (force: boolean) => {
      const startedOn = connectionRevision();
      void useConfigStore
        .getState()
        .fetchConfig(force)
        .then((cfg) => {
          // /v1/models needs a client API key; without one there is nothing to count.
          const key = cfg.apiKeys?.find((k) => k.trim())?.trim();
          // A config read on an earlier login must not load models into this one.
          if (key && startedOn === connectionRevision()) return useModelsStore.getState().fetchModels(apiBase, key, force);
        })
        .catch(() => undefined);
    };
    load(false);
    const onRefresh = () => load(true);
    window.addEventListener('prox:refresh', onRefresh);
    return () => window.removeEventListener('prox:refresh', onRefresh);
  }, [apiBase]);

  const files = credentials.data;
  const traffic = useMemo(() => buildTraffic(usage.data ?? {}, files ?? []), [usage.data, files]);
  const keyCounts = useMemo(() => (config ? providerKeyCounts(config) : null), [config]);

  return {
    files,
    filesError: credentials.error,
    usageError: usage.error,
    loading: credentials.loading || usage.loading,
    traffic,
    keyCounts,
    modelCount:
      !config?.apiKeys?.some((k) => k.trim()) || modelsLoading || modelsError ? null : models.length,
  };
}

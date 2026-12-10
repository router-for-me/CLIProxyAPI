import { captureApiCallApi, getApiCallErrorMessage } from '@/services/api/apiCall';
import { authFilesApi } from '@/services/api/authFiles';
import { useConfigStore } from '@/stores/useConfigStore';
import { captureQuotaCacheGeneration, commitIfQuotaCacheCurrent } from '@/stores/useQuotaStore';
import type { AntigravityQuotaGroup, GoogleUltraQuotaState } from '@/types';
import { normalizeAuthIndex } from '@/utils/authIndex';
import { isRecord } from '@/utils/helpers';
import { createStatusError, isDisabledAuthFile, resolveAuthProvider } from '@/utils/quota';
import type { QuotaProviderData } from '../types';

export function parseGoogleUltraGroup(model: string, body: unknown): AntigravityQuotaGroup | null {
  if (!isRecord(body) || !Array.isArray(body.quotaItems) || !body.quotaItems.length) return null;
  const buckets: AntigravityQuotaGroup['buckets'] = [];
  for (const item of body.quotaItems) {
    if (!isRecord(item) || typeof item.type !== 'string' || !item.type.trim()) return null;
    // Proto3 omits scalar zeroes; only a valid quota item can imply exhaustion.
    const percent = item.remainingPercentage === undefined ? 0 : item.remainingPercentage;
    if (typeof percent !== 'number' || !Number.isFinite(percent) || percent < 0 || percent > 100) {
      return null;
    }
    const resetTime = typeof item.resetTime === 'string' ? item.resetTime : undefined;
    const resetAtMs = resetTime ? Date.parse(resetTime) : NaN;
    buckets.push({
      id: `${model}:${item.type}:${buckets.length}`,
      label: item.type,
      remainingFraction: percent / 100,
      resetTime: Number.isFinite(resetAtMs) ? resetTime : undefined,
      resetAtMs: Number.isFinite(resetAtMs) ? resetAtMs : null,
    });
  }
  return { id: model, label: model, buckets };
}

type Data = Pick<GoogleUltraQuotaState, 'groups' | 'modelErrors'>;
export const GOOGLE_ULTRA_CONFIG: QuotaProviderData<GoogleUltraQuotaState, Data> = {
  type: 'google-ultra',
  i18nPrefix: 'google_ultra_quota',
  filterFn: (file) => resolveAuthProvider(file) === 'google-ultra' && !isDisabledAuthFile(file),
  fetchQuota: async (file, t) => {
    const authIndex = normalizeAuthIndex(file.authIndex ?? file.auth_index);
    if (!authIndex) throw new Error(t('plugin_quota.missing_auth_index'));
    const generation = captureQuotaCacheGeneration(file.name);
    const current = () => commitIfQuotaCacheCurrent(generation, () => {});
    const api = captureApiCallApi(current);
    const [config, definitions] = await Promise.all([
      useConfigStore.getState().fetchConfig(),
      authFilesApi.getModelDefinitions('google-ultra'),
    ]);
    const version = config.googleUltraClientVersion;
    if (!version) throw new Error(t('auth_login.google_ultra_config_required'));
    const models = new Set(
      definitions
        .map((model) => model.id)
        .filter((id) => typeof id === 'string' && /^[\w.-]+$/.test(id))
    );
    const groups: AntigravityQuotaGroup[] = [];
    const modelErrors: string[] = [];
    let firstError: unknown;
    for (const model of models) {
      if (!current()) throw new Error(t('common.unknown_error'));
      try {
        const result = await api.request({
          method: 'GET',
          authIndex,
          url: `https://generativelanguage.googleapis.com/v1alpha/models/${encodeURIComponent(model)}:getUsagePerUserQuota`,
          header: {
            Authorization: 'Bearer $TOKEN$',
            Accept: 'application/json',
            'User-Agent': version,
            'x-goog-api-client': version,
          },
        });
        if (result.statusCode < 200 || result.statusCode >= 300) {
          throw createStatusError(getApiCallErrorMessage(result), result.statusCode);
        }
        const group = parseGoogleUltraGroup(model, result.body);
        if (!group) throw new Error(t('plugin_quota.empty_data'));
        groups.push(group);
      } catch (error) {
        firstError ??= error;
        modelErrors.push(
          `${model}: ${error instanceof Error ? error.message : t('common.unknown_error')}`
        );
      }
    }
    if (!groups.length) throw firstError ?? new Error(t('plugin_quota.empty_data'));
    return { groups, modelErrors };
  },
  storeSelector: (state) => state.googleUltraQuota,
  storeSetter: 'setGoogleUltraQuota',
  buildLoadingState: () => ({ status: 'loading', groups: [] }),
  buildSuccessState: (data) => ({ status: 'success', ...data }),
  buildErrorState: (error, errorStatus) => ({ status: 'error', groups: [], error, errorStatus }),
};

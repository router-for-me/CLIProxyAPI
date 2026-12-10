import { apiClient } from '@/services/api';
import { isRecord } from '@/utils/helpers';
import type { ModelGroup } from './logic';

const MODEL_GROUPS_PATH = '/observability/usage/models/groups';

export const normalizeModelGroups = (raw: unknown): ModelGroup[] => {
  const groups = isRecord(raw) && Array.isArray(raw.groups) ? raw.groups : [];
  return groups.filter(isRecord).flatMap((group) => {
    const name = typeof group.name === 'string' ? group.name.trim() : '';
    if (!name) return [];
    const models = Array.isArray(group.models)
      ? group.models.filter((model): model is string => typeof model === 'string')
      : [];
    return [{ name, models }];
  });
};

export const modelGroupsApi = {
  list: async (): Promise<ModelGroup[]> => {
    try {
      return normalizeModelGroups(await apiClient.get<unknown>(MODEL_GROUPS_PATH));
    } catch (error) {
      if (isRecord(error) && error.status === 404) {
        throw new Error('This server has no model groups endpoint. Update CLIProxyAPI to a version with model limits.');
      }
      throw error;
    }
  },

  /** Adds a group, or replaces the one with the same name (case-insensitive). Empty models match by name. */
  save: (name: string, models: string[]) =>
    apiClient.post(MODEL_GROUPS_PATH, { name, ...(models.length > 0 ? { models } : {}) }),

  remove: (name: string) => apiClient.delete(MODEL_GROUPS_PATH, { params: { name } }),
};

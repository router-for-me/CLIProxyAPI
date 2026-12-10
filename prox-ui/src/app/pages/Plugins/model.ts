import { pluginStoreApi, pluginsApi } from '@/services/api';
import type { PluginListEntry, PluginStoreEntry } from '@/types';
import { normalizeApiBase } from '@/utils/connection';
import { createResource } from '~/lib/resource';

export const useInstalledPlugins = createResource(() => pluginsApi.list());
export const usePluginStore = createResource(() => pluginStoreApi.list());

export const pluginTitle = (plugin: PluginListEntry) => plugin.metadata?.name || plugin.id;
export const storeTitle = (entry: PluginStoreEntry) => entry.name || entry.id;

/**
 * `effective_enabled = plugins.enabled && enabled && registered` on the backend,
 * so the first false term is the reason a plugin is not running.
 */
export type PluginStatus = 'active' | 'disabled' | 'paused' | 'notLoaded';

export function pluginStatus(plugin: PluginListEntry, pluginsEnabled: boolean): PluginStatus {
  if (plugin.effectiveEnabled) return 'active';
  if (!plugin.enabled) return 'disabled';
  if (!pluginsEnabled) return 'paused';
  return 'notLoaded';
}

export const STATUS_LABEL: Record<PluginStatus, string> = {
  active: 'Running',
  disabled: 'Disabled',
  paused: 'Paused globally',
  notLoaded: 'Not loaded',
};

/** Registry logos are HTML-escaped; server-relative logos resolve against the API base. */
export function resolveLogo(value: string, apiBase: string): string {
  const url = value.trim().replace(/&amp;/g, '&');
  if (!url.startsWith('/')) return url;
  const base = normalizeApiBase(apiBase);
  return base ? `${base}${url}` : url;
}

export const repositoryUrl = (repository: string) =>
  !repository || /^https?:\/\//i.test(repository)
    ? repository
    : `https://github.com/${repository.replace(/^\/+/, '')}`;

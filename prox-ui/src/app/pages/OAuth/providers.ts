import { useEffect, useState } from 'react';
import { pluginsApi } from '@/services/api';
import { useAuthStore } from '@/stores';
import type { AuthFileItem, PluginListEntry } from '@/types';
import { normalizeApiBase } from '@/utils/connection';
import { normalizeOAuthProviderKey } from '@/utils/providerKeys';

export type FlowKind = 'device' | 'browser' | 'plugin';

export interface OAuthProvider {
  /** Provider key sent to `/oauth/auth-url`. */
  id: string;
  name: string;
  description: string;
  flow: FlowKind;
  /** Key for ProviderIcon, or an image URL for plugin providers. */
  icon: { type: string } | { src: string };
  /** Auth-file type this login produces, used to count existing credentials. */
  credentialType: string;
  /** Whether the backend accepts a pasted redirect URL for this provider (remote browsers). */
  manualCallback: boolean;
  /** Short caveat shown in the dialog. */
  note?: string;
}

/** Built-in OAuth logins the backend supports (services/api/oauth.ts BuiltInOAuthProvider). */
export const BUILTIN_PROVIDERS: OAuthProvider[] = [
  {
    id: 'anthropic',
    name: 'Claude',
    description: 'Claude Pro or Max subscription',
    flow: 'browser',
    icon: { type: 'claude' },
    credentialType: 'claude',
    manualCallback: true,
  },
  {
    id: 'antigravity',
    name: 'Antigravity',
    description: 'Google account',
    flow: 'browser',
    icon: { type: 'antigravity' },
    credentialType: 'antigravity',
    manualCallback: true,
    note: 'Sign in with a Google account.',
  },
  {
    id: 'codex',
    name: 'Codex',
    description: 'ChatGPT account',
    flow: 'browser',
    icon: { type: 'codex' },
    credentialType: 'codex',
    manualCallback: true,
  },
  {
    id: 'xai',
    name: 'xAI',
    description: 'Grok account',
    flow: 'browser',
    icon: { type: 'xai' },
    credentialType: 'xai',
    manualCallback: true,
  },
  {
    id: 'kimi',
    name: 'Kimi China',
    description: 'kimi.com accounts',
    flow: 'device',
    icon: { type: 'kimi' },
    credentialType: 'kimi',
    manualCallback: false,
    note: 'For kimi.com (China) accounts only. International accounts use Kimi International.',
  },
  {
    id: 'kimi-ai',
    name: 'Kimi International',
    description: 'kimi.ai accounts, saved separately',
    flow: 'device',
    icon: { type: 'kimi' },
    credentialType: 'kimi-ai',
    manualCallback: false,
    note: 'For kimi.ai (international) accounts only. Saved as a separate kimi-ai credential.',
  },
  {
    id: 'devin',
    name: 'Devin',
    description: 'Devin account',
    flow: 'browser',
    icon: { type: 'devin' },
    credentialType: 'devin',
    manualCallback: true,
    note: 'Complete authorization within five minutes.',
  },
  {
    id: 'meta',
    name: 'Muse (Meta)',
    description: 'Meta account',
    flow: 'device',
    icon: { type: 'meta' },
    credentialType: 'meta',
    manualCallback: false,
  },
  {
    id: 'copilot',
    name: 'GitHub Copilot',
    description: 'GitHub account with Copilot',
    flow: 'device',
    icon: { type: 'copilot' },
    credentialType: 'copilot',
    manualCallback: false,
  },
];

export const FLOW_LABEL: Record<FlowKind, string> = {
  device: 'Device code',
  browser: 'Browser',
  plugin: 'Plugin',
};

const credentialKey = (file: AuthFileItem) =>
  normalizeOAuthProviderKey(String(file.type ?? file.provider ?? ''));

/** Number of existing credentials per auth-file type. */
export function countCredentials(files: AuthFileItem[] | null): Map<string, number> {
  const counts = new Map<string, number>();
  for (const file of files ?? []) {
    const key = credentialKey(file);
    counts.set(key, (counts.get(key) ?? 0) + 1);
  }
  return counts;
}

const resolveAssetUrl = (value: string, apiBase: string) => {
  const trimmed = value.trim();
  if (!trimmed || /^(https?:|data:|blob:)/i.test(trimmed) || !trimmed.startsWith('/')) return trimmed;
  const base = normalizeApiBase(apiBase);
  return base ? `${base}${trimmed}` : trimmed;
};

/** Enabled plugins that declare OAuth logins; one row per declared provider. */
function pluginProviders(plugins: PluginListEntry[], apiBase: string): OAuthProvider[] {
  const seen = new Set(BUILTIN_PROVIDERS.map((p) => p.id));
  return plugins.flatMap((plugin) => {
    if (!plugin.supportsOAuth || !plugin.effectiveEnabled) return [];
    const declared = plugin.oauthProviders?.length
      ? plugin.oauthProviders
      : plugin.oauthProvider
        ? [plugin.oauthProvider]
        : [];
    const title = plugin.metadata?.name?.trim() || plugin.id;
    const logo = plugin.logo || plugin.metadata?.logo || '';
    return declared.flatMap((id) => {
      if (seen.has(id)) return [];
      seen.add(id);
      const entry = plugin.oauthProviderEntries?.find((item) => item.identifier === id);
      return [
        {
          id,
          name: entry?.name?.trim() || title,
          description: `Provided by the ${title} plugin`,
          flow: 'plugin' as const,
          icon: { src: resolveAssetUrl(entry?.logo?.trim() || logo, apiBase) },
          credentialType: normalizeOAuthProviderKey(id),
          manualCallback: true,
        },
      ];
    });
  });
}

export function usePluginProviders(): OAuthProvider[] {
  const apiBase = useAuthStore((state) => state.apiBase);
  const [providers, setProviders] = useState<OAuthProvider[]>([]);
  useEffect(() => {
    let active = true;
    pluginsApi
      .list()
      .then((res) => active && setProviders(pluginProviders(res.plugins, apiBase)))
      .catch(() => active && setProviders([]));
    return () => {
      active = false;
    };
  }, [apiBase]);
  return providers;
}

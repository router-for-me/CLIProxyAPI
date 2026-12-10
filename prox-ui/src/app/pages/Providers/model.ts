import { configApi, providersApi, type NativeProviderFamily } from '@/services/api';
import { useConfigStore } from '@/stores';
import type {
  ApiKeyEntry,
  Config,
  ModelAlias,
  OpenAIProviderConfig,
  ProviderKeyConfig,
} from '@/types';
import { createResource } from '~/lib/resource';

export type Family = NativeProviderFamily | 'openai-compatibility';

interface FamilyInfo {
  id: Family;
  label: string;
  icon: string;
  field: keyof Config;
  baseUrlRequired?: boolean;
}

export const FAMILIES: FamilyInfo[] = [
  { id: 'gemini', label: 'Gemini', icon: 'gemini', field: 'geminiApiKeys' },
  { id: 'interactions', label: 'Gemini Interactions', icon: 'gemini', field: 'interactionsApiKeys' },
  { id: 'claude', label: 'Claude', icon: 'claude', field: 'claudeApiKeys' },
  { id: 'codex', label: 'Codex', icon: 'codex', field: 'codexApiKeys', baseUrlRequired: true },
  { id: 'xai', label: 'xAI', icon: 'xai', field: 'xaiApiKeys', baseUrlRequired: true },
  { id: 'meta', label: 'Meta', icon: 'meta', field: 'metaApiKeys' },
  { id: 'vertex', label: 'Vertex', icon: 'vertex', field: 'vertexApiKeys' },
  {
    id: 'openai-compatibility',
    label: 'OpenAI compatible',
    icon: 'openai',
    field: 'openaiCompatibility',
    baseUrlRequired: true,
  },
];

export const familyInfo = (id: Family) => FAMILIES.find((f) => f.id === id)!;

/** These families accept a member without a key when the group has a base URL. */
const ENDPOINT_ONLY = new Set<Family>(['gemini', 'interactions', 'codex', 'claude', 'xai']);
export const keyOptional = (family: Family) => ENDPOINT_ONLY.has(family);

export type Row =
  | { id: string; kind: 'native'; family: NativeProviderFamily; config: ProviderKeyConfig }
  | { id: string; kind: 'openai'; family: 'openai-compatibility'; config: OpenAIProviderConfig };

export const useProviderConfig = createResource<Config>(() => configApi.getConfig());

export function buildRows(config: Config | null): Row[] {
  if (!config) return [];
  return FAMILIES.flatMap((f): Row[] => {
    const list = (config[f.field] ?? []) as (ProviderKeyConfig | OpenAIProviderConfig)[];
    return list.map((item, i) => {
      const where = item.source ? `${item.source.groupIndex}.${item.source.keyIndex ?? ''}` : i;
      const id = `${f.id}:${where}`;
      return f.id === 'openai-compatibility'
        ? { id, kind: 'openai', family: f.id, config: item as OpenAIProviderConfig }
        : { id, kind: 'native', family: f.id, config: item as ProviderKeyConfig };
    });
  });
}

/** Native keys have no disabled flag: a `*` in excluded models turns the key off. */
const DISABLE_ALL = '*';
const withoutDisableAll = (list?: string[]) => (list ?? []).filter((m) => m.trim() !== DISABLE_ALL);

export const rowEnabled = (row: Row) =>
  row.kind === 'openai'
    ? !row.config.disabled
    : !(row.config.excludedModels ?? []).some((m) => m.trim() === DISABLE_ALL);

export const rowExcluded = (row: Row) => (row.kind === 'native' ? withoutDisableAll(row.config.excludedModels) : []);

export const rowKeys = (row: Row) =>
  row.kind === 'openai' ? row.config.apiKeyEntries.map((e) => e.apiKey) : row.config.apiKey ? [row.config.apiKey] : [];

export function rowName(row: Row): string {
  if (row.kind === 'openai') return row.config.name;
  const name = row.config.source?.group.name;
  return typeof name === 'string' && name.trim() ? name : familyInfo(row.family).label;
}

export function rowProxy(row: Row): string | undefined {
  if (row.kind === 'native') return row.config.proxyUrl;
  const proxies = new Set(row.config.apiKeyEntries.map((e) => e.proxyUrl).filter(Boolean));
  return proxies.size === 1 ? [...proxies][0] : proxies.size ? `${proxies.size} proxies` : undefined;
}

/** Proxy URLs may embed credentials; show only scheme and host. */
export function displayProxy(value: string): string {
  try {
    const url = new URL(value);
    return `${url.protocol}//${url.host}`;
  } catch {
    return value.replace(/\/\/[^@/]*@/, '//');
  }
}

export function maskKey(key: string): string {
  if (!key) return '';
  if (key.length <= 12) return '••••••••';
  return `${key.slice(0, 4)}••••${key.slice(-4)}`;
}

/* ------------------------------------------------------------------ form */

export interface HeaderRow {
  key: string;
  value: string;
}

export interface Draft {
  family: Family;
  name: string;
  apiKey: string;
  keys: ApiKeyEntry[];
  baseUrl: string;
  proxyUrl: string;
  prefix: string;
  headers: HeaderRow[];
  /** Existing rows keep their sourceIndex so the backend keeps their metadata; new rows use null. */
  models: ModelAlias[];
  excluded: string;
  enabled: boolean;
}

export function emptyDraft(family: Family): Draft {
  return {
    family,
    name: '',
    apiKey: '',
    keys: [{ apiKey: '' }],
    baseUrl: '',
    proxyUrl: '',
    prefix: '',
    headers: [],
    models: [],
    excluded: '',
    enabled: true,
  };
}

export function draftFromRow(row: Row): Draft {
  const c = row.config;
  const base: Draft = {
    ...emptyDraft(row.family),
    baseUrl: c.baseUrl ?? '',
    prefix: c.prefix ?? '',
    headers: Object.entries(c.headers ?? {}).map(([key, value]) => ({ key, value })),
    models: (c.models ?? []).map((m) => ({ ...m })),
    enabled: rowEnabled(row),
  };
  if (row.kind === 'openai') {
    return {
      ...base,
      name: row.config.name,
      keys: row.config.apiKeyEntries.length ? row.config.apiKeyEntries.map((e) => ({ ...e })) : [{ apiKey: '' }],
    };
  }
  return {
    ...base,
    apiKey: row.config.apiKey,
    proxyUrl: row.config.proxyUrl ?? '',
    excluded: rowExcluded(row).join('\n'),
  };
}

const parseList = (text: string) =>
  text
    .split(/[\n,]+/)
    .map((v) => v.trim())
    .filter((v) => v && v !== DISABLE_ALL);

const headersObject = (rows: HeaderRow[]) => {
  const out: Record<string, string> = {};
  for (const row of rows) if (row.key.trim()) out[row.key.trim()] = row.value;
  return Object.keys(out).length ? out : undefined;
};

const cleanModels = (models: ModelAlias[]) => {
  const list = models
    .filter((m) => m.name.trim())
    .map((m) => ({ ...m, name: m.name.trim(), alias: m.alias?.trim() || undefined }));
  return list.length ? list : undefined;
};

const opt = (v: string) => v.trim() || undefined;

/** Returns an error message, or null when the draft can be saved. */
export function validate(draft: Draft): string | null {
  const info = familyInfo(draft.family);
  if (draft.family === 'openai-compatibility' && !draft.name.trim()) return 'Name is required.';
  if (info.baseUrlRequired && !draft.baseUrl.trim()) return 'Base URL is required.';
  if (draft.family !== 'openai-compatibility' && !draft.apiKey.trim()) {
    if (!ENDPOINT_ONLY.has(draft.family) || !draft.baseUrl.trim()) return 'API key is required.';
  }
  if (draft.headers.some((h) => !h.key.trim() && h.value.trim())) return 'Every header needs a name.';
  if (draft.models.some((m) => !m.name.trim() && m.alias?.trim())) return 'Every model alias needs an upstream model.';
  return null;
}

const nativeApi = {
  gemini: [providersApi.createGeminiKey, providersApi.updateGeminiKey, providersApi.deleteGeminiKey],
  interactions: [
    providersApi.createInteractionsKey,
    providersApi.updateInteractionsKey,
    providersApi.deleteInteractionsKey,
  ],
  codex: [providersApi.createCodexConfig, providersApi.updateCodexConfig, providersApi.deleteCodexConfig],
  meta: [providersApi.createMetaConfig, providersApi.updateMetaConfig, providersApi.deleteMetaConfig],
  xai: [providersApi.createXAIConfig, providersApi.updateXAIConfig, providersApi.deleteXAIConfig],
  claude: [providersApi.createClaudeConfig, providersApi.updateClaudeConfig, providersApi.deleteClaudeConfig],
  vertex: [providersApi.createVertexConfig, providersApi.updateVertexConfig, providersApi.deleteVertexConfig],
} satisfies Record<
  NativeProviderFamily,
  [
    (config: ProviderKeyConfig) => Promise<unknown>,
    (apiKey: string, baseUrl: string | undefined, config: ProviderKeyConfig) => Promise<unknown>,
    (apiKey: string, baseUrl: string | undefined, source: ProviderKeyConfig['source']) => Promise<unknown>,
  ]
>;

/** Other pages read the config store; drop its cache so they see the write. */
const afterWrite = () => useConfigStore.getState().clearCache();

export async function saveDraft(draft: Draft, original?: Row): Promise<void> {
  if (draft.family === 'openai-compatibility') {
    const prev = original?.kind === 'openai' ? original.config : undefined;
    const config: OpenAIProviderConfig = {
      ...prev,
      name: draft.name.trim(),
      baseUrl: draft.baseUrl.trim(),
      apiKeyEntries: draft.keys
        .filter((k) => k.apiKey.trim())
        .map((k) => ({ ...k, apiKey: k.apiKey.trim(), proxyUrl: k.proxyUrl?.trim() || undefined })),
      prefix: opt(draft.prefix),
      headers: headersObject(draft.headers),
      models: cleanModels(draft.models),
      // Avoid writing `disabled: false` onto providers that never had the field.
      disabled: draft.enabled ? (prev?.disabled === undefined ? undefined : false) : true,
    };
    if (prev) await providersApi.updateOpenAIProvider(prev.name, prev.sourceIndex ?? 0, config);
    else await providersApi.createOpenAIProvider(config);
  } else {
    const prev = original?.kind === 'native' ? original.config : undefined;
    const excluded = parseList(draft.excluded);
    const config: ProviderKeyConfig = {
      ...prev,
      apiKey: draft.apiKey.trim(),
      baseUrl: opt(draft.baseUrl),
      proxyUrl: opt(draft.proxyUrl),
      prefix: opt(draft.prefix),
      headers: headersObject(draft.headers),
      models: cleanModels(draft.models),
      excludedModels: draft.enabled ? (excluded.length ? excluded : undefined) : [...excluded, DISABLE_ALL],
    };
    const [create, update] = nativeApi[draft.family];
    if (prev) await update(prev.apiKey, prev.baseUrl, config);
    else await create(config);
  }
  afterWrite();
}

export async function setEnabled(row: Row, enabled: boolean): Promise<void> {
  if (row.kind === 'openai') {
    await providersApi.updateOpenAIProviderDisabled(row.config.sourceIndex ?? 0, !enabled, row.config.source);
  } else {
    const rest = withoutDisableAll(row.config.excludedModels);
    const excludedModels = enabled ? (rest.length ? rest : undefined) : [...rest, DISABLE_ALL];
    await nativeApi[row.family][1](row.config.apiKey, row.config.baseUrl, { ...row.config, excludedModels });
  }
  afterWrite();
}

export async function deleteRow(row: Row): Promise<void> {
  if (row.kind === 'openai') {
    await providersApi.deleteOpenAIProvider(row.config.sourceIndex ?? 0, row.config.source);
  } else {
    const source = row.config.source;
    const keys = source?.group.keys;
    if (source && Array.isArray(keys) && keys.length <= 1) {
      // The group would be left empty; remove it with its endpoint and defaults.
      const { groupIndex, group, groups } = source;
      await providersApi.deleteNativeGroup(row.family, { groupIndex, group, groups });
    } else {
      await nativeApi[row.family][2](row.config.apiKey, row.config.baseUrl, source);
    }
  }
  afterWrite();
}

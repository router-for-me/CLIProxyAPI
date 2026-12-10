import { isScalar, parseAllDocuments, parseDocument } from 'yaml';

export type SettingValue = boolean | string | number;

type Base = { id: string; path: string[]; label: string; description: string; restart?: boolean };

export type SettingField =
  | (Base & { type: 'boolean'; fallback: boolean })
  | (Base & { type: 'text'; placeholder?: string })
  | (Base & { type: 'number'; min: number; unit?: string })
  | (Base & { type: 'select'; options: { value: string; label: string }[]; fallback: string });

export type SettingSection = { title: string; fields: SettingField[] };

/** Written through its own v8 route instead of PATCH /config. */
export const REQUEST_LOG_ID = 'request-log';

export const SECTIONS: SettingSection[] = [
  {
    title: 'Logging',
    fields: [
      {
        id: 'debug',
        path: ['observability', 'logs', 'debug'],
        type: 'boolean',
        fallback: false,
        label: 'Debug mode',
        description: 'Verbose server logs for troubleshooting.',
      },
      {
        id: REQUEST_LOG_ID,
        path: ['observability', 'logs', 'request-log'],
        type: 'boolean',
        fallback: false,
        label: 'Request log',
        description: 'Record every proxied request and response for the Logs viewer.',
      },
      {
        id: 'logging-to-file',
        path: ['observability', 'logs', 'logging-to-file'],
        type: 'boolean',
        fallback: false,
        label: 'Log to file',
        description: 'Write logs to rotating files instead of stdout only.',
      },
      {
        id: 'logs-max-total-size-mb',
        path: ['observability', 'logs', 'logs-max-total-size-mb'],
        type: 'number',
        min: 0,
        unit: 'MB',
        label: 'Log size limit',
        description: 'Total size of log files before the oldest are removed. 0 means no limit.',
      },
      {
        id: 'usage-statistics-enabled',
        path: ['observability', 'usage', 'usage-statistics-enabled'],
        type: 'boolean',
        fallback: false,
        label: 'Usage statistics',
        description: 'Keep in-memory request and token counts for the dashboard.',
      },
    ],
  },
  {
    title: 'Network',
    fields: [
      {
        id: 'proxy-url',
        path: ['requests', 'proxy-url'],
        type: 'text',
        placeholder: 'socks5://host:1080',
        label: 'Proxy URL',
        description: 'Global outbound proxy for upstream requests. Leave empty to connect directly.',
      },
      {
        id: 'request-retry',
        path: ['routing', 'retry', 'request-retry'],
        type: 'number',
        min: 0,
        label: 'Request retries',
        description: 'How many times a failed upstream request is retried.',
      },
      {
        id: 'max-retry-interval',
        path: ['routing', 'retry', 'max-retry-interval'],
        type: 'number',
        min: 0,
        unit: 's',
        label: 'Max retry interval',
        description: 'Longest cooldown wait between retry rounds. 0 skips the wait.',
      },
    ],
  },
  {
    title: 'Routing',
    fields: [
      {
        id: 'strategy',
        path: ['routing', 'strategy'],
        type: 'select',
        fallback: 'round-robin',
        options: [
          { value: 'round-robin', label: 'Round robin' },
          { value: 'weighted-round-robin', label: 'Weighted round robin' },
          { value: 'fill-first', label: 'Fill first' },
        ],
        label: 'Routing strategy',
        description: 'How requests are spread across credentials of the same provider.',
      },
      {
        id: 'session-affinity',
        path: ['routing', 'session-affinity'],
        type: 'boolean',
        fallback: false,
        label: 'Session affinity',
        description: 'Keep a conversation on the same credential across requests.',
      },
      {
        id: 'disable-cooling',
        path: ['routing', 'cooldown', 'disable-cooling'],
        type: 'boolean',
        fallback: false,
        label: 'Disable cooldown',
        description: 'Never pause a credential or model after upstream failures.',
      },
      {
        id: 'force-model-prefix',
        path: ['routing', 'force-model-prefix'],
        type: 'boolean',
        fallback: false,
        label: 'Force model prefix',
        description: 'Unprefixed model names only use credentials without a prefix.',
      },
      {
        id: 'antigravity-credits',
        path: ['oauth', 'providers', 'antigravity', 'antigravity-credits'],
        type: 'boolean',
        fallback: false,
        label: 'Use Antigravity credits',
        description: 'When quota is exceeded, let Antigravity requests spend account credits.',
      },
    ],
  },
  {
    title: 'Access',
    fields: [
      {
        id: 'allow-remote',
        path: ['management', 'allow-remote'],
        type: 'boolean',
        fallback: false,
        label: 'Allow remote management',
        description: 'Accept management API calls from hosts other than localhost.',
      },
      {
        id: 'ws-auth',
        path: ['oauth', 'providers', 'aistudio', 'ws-auth'],
        type: 'boolean',
        fallback: true,
        label: 'WebSocket authentication',
        description: 'Require an API key for AI Studio WebSocket connections.',
      },
      {
        id: 'commercial-mode',
        path: ['server', 'commercial-mode'],
        type: 'boolean',
        fallback: false,
        restart: true,
        label: 'Commercial mode',
        description: 'Skip high-overhead middleware to handle more concurrent requests.',
      },
    ],
  },
];

export const FIELDS = SECTIONS.flatMap((section) => section.fields);

const isRecord = (value: unknown): value is Record<string, unknown> =>
  value !== null && typeof value === 'object' && !Array.isArray(value);

/** yaml.v3 also decodes the YAML 1.1 spellings as booleans. */
function readBoolean(value: unknown, fallback: boolean): boolean {
  if (typeof value === 'boolean') return value;
  if (typeof value !== 'string') return fallback;
  if (/^(y|yes|on|true)$/i.test(value)) return true;
  if (/^(n|no|off|false)$/i.test(value)) return false;
  return fallback;
}

export function readSetting(config: unknown, field: SettingField): SettingValue {
  const raw = field.path.reduce<unknown>((v, key) => (isRecord(v) ? v[key] : undefined), config);
  switch (field.type) {
    case 'boolean':
      return readBoolean(raw, field.fallback);
    case 'number':
      return typeof raw === 'number' ? raw : 0;
    case 'select':
      return typeof raw === 'string' && raw ? raw : field.fallback;
    case 'text':
      return typeof raw === 'string' ? raw : '';
  }
}

export type Overrides = Record<string, SettingValue>;

/** Nested JSON merge patch for PATCH /config, without the request-log field. */
export function buildPatch(overrides: Overrides): Record<string, unknown> {
  const patch: Record<string, unknown> = {};
  for (const field of FIELDS) {
    if (field.id === REQUEST_LOG_ID || !(field.id in overrides)) continue;
    let node = patch;
    field.path.slice(0, -1).forEach((key) => {
      node[key] = isRecord(node[key]) ? node[key] : {};
      node = node[key] as Record<string, unknown>;
    });
    node[field.path[field.path.length - 1]] = overrides[field.id];
  }
  return patch;
}

const YAML_OUTPUT = { lineWidth: 0 } as const;

/**
 * config.yaml may be a multi-document stream. The server reads settings from the
 * first document, validates the rest and keeps them byte-for-byte.
 */
function splitStream(text: string) {
  const [first] = parseAllDocuments(text);
  if (!first) return { first: parseDocument(text), rest: '' };
  return { first, rest: text.slice(first.range[2]) };
}

/** Validates the whole stream and returns the first document as plain data. */
export function parseConfig(text: string): { value: unknown; error: string | null } {
  try {
    const docs = parseAllDocuments(text);
    const problem = docs.flatMap((doc) => doc.errors)[0];
    if (problem) return { value: null, error: problem.message };
    return { value: docs[0]?.toJS() ?? null, error: null };
  } catch (error) {
    return { value: null, error: error instanceof Error ? error.message : String(error) };
  }
}

/** Re-serialize the first document so the preview only shows value changes. */
export function normalizeYaml(text: string): string {
  const { first, rest } = splitStream(text);
  return first.toString(YAML_OUTPUT) + rest;
}

/** What config.yaml will look like once the overrides are applied, for the preview. */
export function applyOverrides(text: string, overrides: Overrides): string {
  const { first, rest } = splitStream(text);
  for (const field of FIELDS) {
    if (!(field.id in overrides)) continue;
    // A bare section such as `routing:` is a null scalar, and setIn cannot descend into it.
    for (let depth = 1; depth < field.path.length; depth++) {
      const prefix = field.path.slice(0, depth);
      const node = first.getIn(prefix, true);
      if (isScalar(node) && node.value === null) first.setIn(prefix, first.createNode({}));
    }
    first.setIn(field.path, overrides[field.id]);
  }
  return first.toString(YAML_OUTPUT) + rest;
}

export function matchesSearch(field: SettingField, query: string): boolean {
  if (!query) return true;
  const haystack = `${field.label} ${field.description} ${field.path.join('.')}`.toLowerCase();
  return query
    .toLowerCase()
    .split(/\s+/)
    .every((term) => haystack.includes(term));
}

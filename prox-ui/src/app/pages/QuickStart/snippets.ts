/** A POSIX shell single-quoted literal: nothing inside is expanded, `'` is closed, escaped and reopened. */
export const shellQuote = (value: string) => `'${value.replace(/'/g, `'\\''`)}'`;

const TOML_ESCAPES: Record<string, string> = {
  '"': '\\"',
  '\\': '\\\\',
  '\b': '\\b',
  '\t': '\\t',
  '\n': '\\n',
  '\f': '\\f',
  '\r': '\\r',
};
const tomlEscape = (c: string) => TOML_ESCAPES[c] ?? `\\u${c.charCodeAt(0).toString(16).padStart(4, '0')}`;

/** A TOML basic string: quotes, backslashes and control characters escaped. */
export const tomlString = (value: string) => `"${value.replace(/["\\\u0000-\u001f\u007f]/g, tomlEscape)}"`;

export const codexConfig = (base: string) => `model_provider = "prox"

[model_providers.prox]
name = "prox"
base_url = ${tomlString(`${base}/v1`)}
wire_api = "responses"
supports_websockets = true
env_key = "PROX_API_KEY"`;

export const codexEnv = (key: string) => `export PROX_API_KEY=${shellQuote(key)}`;

export const claudeEnv = (base: string, key: string) => `export ANTHROPIC_BASE_URL=${shellQuote(base)}
export ANTHROPIC_AUTH_TOKEN=${shellQuote(key)}`;

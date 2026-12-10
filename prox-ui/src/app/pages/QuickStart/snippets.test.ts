import { expect, test } from 'bun:test';
import { claudeEnv, codexConfig, codexEnv, shellQuote, tomlString } from './snippets';

const NASTY = [
  'plain',
  '',
  'has space',
  `it's "quoted"`,
  "'",
  "''",
  '$HOME ${PATH} $(id) `id`',
  'back\\slash \\n \\',
  'new\nline\ttab',
  '!history; echo pwned &',
  'ünïcode •••',
];

/** Runs `script` in a real POSIX shell and returns what it printed. */
const sh = (script: string) => {
  const run = Bun.spawnSync(['sh', '-c', script], { env: { PATH: process.env.PATH ?? '' } });
  expect(run.exitCode).toBe(0);
  return run.stdout.toString();
};

test('shellQuote survives a round trip through sh', () => {
  for (const value of NASTY) expect(sh(`printf %s ${shellQuote(value)}`)).toBe(value);
});

test('the export snippets set exactly the given values', () => {
  for (const value of NASTY) {
    expect(sh(`${codexEnv(value)}\nprintf %s "$PROX_API_KEY"`)).toBe(value);
    const base = `https://host/${value}`;
    expect(sh(`${claudeEnv(base, value)}\nprintf '%s|%s' "$ANTHROPIC_BASE_URL" "$ANTHROPIC_AUTH_TOKEN"`)).toBe(
      `${base}|${value}`
    );
  }
});

test('tomlString survives a round trip through a TOML parser', () => {
  for (const value of [...NASTY, '\u0000\u001f\u007f']) {
    expect(Bun.TOML.parse(`v = ${tomlString(value)}`)).toEqual({ v: value });
  }
});

test('codexConfig points Codex at the base URL', () => {
  const base = 'http://my "host"\\x:8317';
  expect(Bun.TOML.parse(codexConfig(base))).toEqual({
    model_provider: 'prox',
    model_providers: {
      prox: {
        name: 'prox',
        base_url: `${base}/v1`,
        wire_api: 'responses',
        supports_websockets: true,
        env_key: 'PROX_API_KEY',
      },
    },
  });
});

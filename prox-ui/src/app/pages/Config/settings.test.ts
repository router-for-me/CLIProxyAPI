import { expect, test } from 'bun:test';
import { FIELDS, applyOverrides, normalizeYaml, parseConfig, readSetting } from './settings';

const debug = FIELDS.find((field) => field.id === 'debug')!;
const STREAM = 'observability:\n  logs:\n    debug: false\n---\n# kept as written\nextra:   {a: 1}\n';

test('a two-document config parses and settings read the first document', () => {
  const { value, error } = parseConfig(STREAM);
  expect(error).toBeNull();
  expect(readSetting(value, debug)).toBe(false);
});

test('an error in a trailing document is reported', () => {
  expect(parseConfig('debug: true\n---\nextra: [\n').error).not.toBeNull();
});

test('setting overrides change the first document and keep trailing documents intact', () => {
  const after = applyOverrides(STREAM, { debug: true });
  expect(after).toBe('observability:\n  logs:\n    debug: true\n---\n# kept as written\nextra:   {a: 1}\n');
  expect(normalizeYaml(STREAM)).toBe(STREAM);
});

test('saves a setting under a bare section header', () => {
  const after = applyOverrides('observability:\nport: 8317\n', { debug: true });
  expect(after).toBe('observability:\n  logs:\n    debug: true\nport: 8317\n');
});

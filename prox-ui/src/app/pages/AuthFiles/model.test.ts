import { expect, test } from 'bun:test';
import type { AuthFileItem } from '@/types';
import { countSourcePaths, credentialId, credentialRetryMs, fileActionBlocker, statusOf } from './model';

const NOW = Date.parse('2026-12-09T12:00:00Z');
const file = (extra: Partial<AuthFileItem> = {}): AuthFileItem => ({
  name: 'codex-a.json',
  id: 'codex-a.json',
  source: 'file',
  path: '/auths/codex-a.json',
  ...extra,
});

test('a persistent failure without a retry deadline is an error, not a cooldown', () => {
  expect(statusOf(file({ unavailable: true, status: 'error', statusMessage: 'token expired' }), NOW)).toBe('error');
  expect(statusOf(file({ unavailable: true, status: 'error' }), NOW)).toBe('error');
});

test('an unavailable credential with a future retry deadline is cooling', () => {
  const cooling = file({ unavailable: true, status: 'error', next_retry_after: '2026-12-09T12:30:00Z' });
  expect(statusOf(cooling, NOW)).toBe('cooling');
  expect(credentialRetryMs(cooling, NOW)).toBe(30 * 60_000);
  expect(statusOf(file({ unavailable: true, status: 'error', next_retry_after: '2026-12-09T11:00:00Z' }), NOW)).toBe('error');
});

test('an active credential cooldown record is cooling', () => {
  const cooling = file({
    unavailable: true,
    status: 'error',
    cooldownSnapshot: {
      receivedAtMs: NOW,
      records: [{ scope: 'credential', reason: 'rate_limit', retryAt: '2026-12-09T12:01:00Z', remainingSeconds: 60 }],
    },
  });
  expect(statusOf(cooling, NOW)).toBe('cooling');
});

test('field edits send the credential id', () => {
  expect(credentialId(file({ id: 'sub/codex-a.json' }))).toBe('sub/codex-a.json');
  expect(credentialId(file({ id: undefined }))).toBe('codex-a.json');
});

test('file actions are blocked unless the row owns its source file', () => {
  const own = file();
  expect(fileActionBlocker(own, countSourcePaths([own]))).toBeNull();
  // Disk-only listing: the name is the file.
  expect(fileActionBlocker({ name: 'x.json' }, new Map())).toBeNull();
  expect(fileActionBlocker(file({ runtimeOnly: true, source: 'memory', path: undefined }), new Map())).not.toBeNull();
  expect(fileActionBlocker(file({ source: 'memory' }), new Map())).not.toBeNull();
  expect(fileActionBlocker(file({ path: '/auths/other.json' }), new Map())).not.toBeNull();
  const a = file({ id: 'multi.json::1', name: 'multi.json', path: '/auths/multi.json' });
  const b = file({ id: 'multi.json::2', name: 'multi.json', path: '/auths/multi.json' });
  expect(fileActionBlocker(a, countSourcePaths([a, b]))).toContain('1 other credential');
});

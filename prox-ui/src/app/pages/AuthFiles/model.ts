import type { AuthFileItem } from '@/types';
import { normalizeOAuthProviderKey } from '@/utils/providerKeys';
import { parseTimestampMs } from '@/utils/timestamp';
import { maskEmail } from '~/lib/format';

export type StatusKind = 'active' | 'error' | 'disabled' | 'cooling' | 'quota' | 'signin';

export const STATUS_LABEL: Record<StatusKind, string> = {
  active: 'Active',
  error: 'Error',
  disabled: 'Disabled',
  cooling: 'Cooling down',
  quota: 'Quota blocked',
  signin: 'Needs sign-in',
};

export const STATUS_TONE = {
  active: 'success',
  error: 'danger',
  disabled: 'neutral',
  cooling: 'warning',
  quota: 'warning',
  signin: 'danger',
} as const satisfies Record<StatusKind, 'neutral' | 'success' | 'warning' | 'danger'>;

/** Providers whose tokens the backend can refresh on demand (mirrors the original UI). */
const MANUAL_REFRESH_PROVIDERS = new Set(['copilot', 'meta', 'antigravity', 'claude', 'codex', 'kimi', 'xai']);
const QUOTA_REASONS = new Set(['quota', 'credential_quota']);
const HEALTHY_MESSAGES = new Set(['ok', 'healthy', 'ready', 'success', 'available']);

/** Same identity the original uses for per-credential pending state. */
export const fileKey = (file: AuthFileItem) => JSON.stringify([file.name, String(file.authIndex ?? '').trim()]);
export const authIndexOf = (file: AuthFileItem) => String(file.authIndex ?? '').trim() || undefined;
export const providerOf = (file: AuthFileItem) =>
  normalizeOAuthProviderKey(String(file.type ?? file.provider ?? '')) || 'unknown';

export const isRuntimeOnly = (file: AuthFileItem) => file.runtimeOnly === true || file.runtimeOnly === 'true';
export const canManualRefresh = (file: AuthFileItem) =>
  !isRuntimeOnly(file) && file.disabled !== true && MANUAL_REFRESH_PROVIDERS.has(providerOf(file));

const text = (value: unknown) => (typeof value === 'string' ? value.trim() : '');

/**
 * Account line: email, then project id, then the file name without `.json`.
 * Never reads `account`: API-key credentials put the key itself there.
 */
export function accountLabel(file: AuthFileItem, showEmails: boolean): string {
  const email = text(file.email);
  if (email) return showEmails ? email : maskEmail(email);
  const project = text(file.projectId);
  if (project) return project;
  return displayFileName(file, showEmails).replace(/\.json$/i, '');
}

/** File names often embed the account email (codex-<hash>-<email>-<plan>.json). */
export function displayFileName(file: AuthFileItem, showEmails: boolean): string {
  const email = text(file.email);
  return !showEmails && email ? file.name.split(email).join(maskEmail(email)) : file.name;
}

export const noteOf = (file: AuthFileItem) => text(file.note);

/** Backend messages are often raw upstream JSON; pull out the human sentence. */
export function readableStatusMessage(file: AuthFileItem): string {
  const raw = text(file.statusMessage ?? file['status_message']);
  if (!raw || HEALTHY_MESSAGES.has(raw.toLowerCase())) return '';
  try {
    const parsed: unknown = JSON.parse(raw);
    if (parsed && typeof parsed === 'object') {
      const record = parsed as Record<string, unknown>;
      const inner = record.error && typeof record.error === 'object' ? (record.error as Record<string, unknown>) : record;
      const message = text(inner.message) || text(record.message) || text(record.error);
      if (message) return message;
    }
  } catch {
    // Not JSON: the message is already prose.
  }
  return raw;
}

export interface ActiveCooldown {
  scope: 'model' | 'credential';
  model?: string;
  reason: string;
  remainingMs: number;
}

/** Active cooldown timers, counted down from the server's remaining_seconds at receipt. */
export function activeCooldowns(file: AuthFileItem, now: number): ActiveCooldown[] {
  const snapshot = file.cooldownSnapshot;
  if (!snapshot?.records) return [];
  const elapsed = Math.max(0, now - snapshot.receivedAtMs);
  return snapshot.records
    .map((r) => ({
      scope: r.scope,
      model: r.modelKey,
      reason: r.reason,
      remainingMs: r.remainingSeconds * 1000 - elapsed,
    }))
    .filter((r) => r.remainingMs > 0);
}

export const needsSignIn = (file: AuthFileItem) =>
  file.recovery?.requiresSignIn === true || file.recovery?.action === 'sign_in';

/** Time left on the server's credential-wide retry deadline; the server drops past deadlines. */
function nextRetryMs(file: AuthFileItem, now: number): number | null {
  const at = parseTimestampMs(file['next_retry_after']);
  return Number.isFinite(at) && at > now ? at - now : null;
}

/**
 * The server reports `unavailable` with status `error` both for an active cooldown and for
 * persistent failures (expired token, terminal unauthorized) that have no retry deadline.
 * Only a live cooldown timer counts as cooling; anything else unavailable is an error.
 */
export function statusOf(file: AuthFileItem, now: number): StatusKind {
  if (file.disabled === true || text(file.status).toLowerCase() === 'disabled') return 'disabled';
  if (needsSignIn(file)) return 'signin';
  const credentialCooldowns = activeCooldowns(file, now).filter((c) => c.scope === 'credential');
  if (file['quota_blocked'] === true || credentialCooldowns.some((c) => QUOTA_REASONS.has(c.reason))) return 'quota';
  if (credentialCooldowns.length || (file.unavailable === true && nextRetryMs(file, now) !== null)) return 'cooling';
  if (file.unavailable === true || text(file.status).toLowerCase() === 'error' || readableStatusMessage(file)) {
    return 'error';
  }
  return 'active';
}

/** Earliest credential-wide cooldown end, for "resets in 2h" hints. */
export function credentialRetryMs(file: AuthFileItem, now: number): number | null {
  const waits = activeCooldowns(file, now)
    .filter((c) => c.scope === 'credential')
    .map((c) => c.remainingMs);
  return waits.length ? Math.min(...waits) : nextRetryMs(file, now);
}

/** The id `PATCH /credentials/fields` resolves first; the file name only matches by FileName. */
export const credentialId = (file: AuthFileItem) => text(file.id) || file.name;

const baseName = (path: string) => path.split(/[\\/]/).pop() ?? '';
export const sourcePathOf = (file: AuthFileItem) => text(file.path);

/**
 * Download, delete and field edits address a credential file by name
 * (`<auth-dir>/<name>` for download, the whole source file for delete).
 * Returns why that cannot target exactly this row, or null when it can.
 * `sharedPaths` counts listed credentials per source path: a file that expands
 * into several credentials (plugin multi-account files) is one file on disk, and
 * the server rejects field edits on its expanded entries.
 */
export function fileActionBlocker(file: AuthFileItem, sharedPaths: Map<string, number>): string | null {
  if (isRuntimeOnly(file)) return 'This credential exists only in memory and has no file.';
  const source = text(file.source);
  // Disk-only listings (no auth manager) carry neither source nor path: the name is the file.
  if (!source && !sourcePathOf(file)) return null;
  const path = sourcePathOf(file);
  if (source !== 'file' || !path) return 'The source file is missing on disk.';
  if (baseName(path) !== file.name) return 'The credential name does not match its source file.';
  const siblings = (sharedPaths.get(path) ?? 1) - 1;
  if (siblings > 0) {
    return `Its source file also holds ${siblings} other ${siblings === 1 ? 'credential' : 'credentials'}.`;
  }
  return null;
}

export function countSourcePaths(files: AuthFileItem[]): Map<string, number> {
  const counts = new Map<string, number>();
  for (const f of files) {
    const path = sourcePathOf(f);
    if (path) counts.set(path, (counts.get(path) ?? 0) + 1);
  }
  return counts;
}

export function lastRefreshMs(file: AuthFileItem): number | null {
  const ms = parseTimestampMs(file['last_refresh'] ?? file.lastRefresh);
  return Number.isFinite(ms) && ms > 0 ? ms : null;
}

export function searchHaystack(file: AuthFileItem, providerLabel: string): string {
  return [file.name, file.email, file.projectId, file.note, providerLabel]
    .map(text)
    .join(' ')
    .toLowerCase();
}

export function downloadBlob(filename: string, blob: Blob) {
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = filename;
  link.rel = 'noopener';
  link.style.display = 'none';
  document.body.appendChild(link);
  link.click();
  window.setTimeout(() => {
    URL.revokeObjectURL(url);
    link.remove();
  }, 1000);
}

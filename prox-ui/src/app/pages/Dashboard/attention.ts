import type { AuthFileItem } from '@/types';
import { parseTimestampMs } from '@/utils/timestamp';

export type AttentionKind = 'signin' | 'quota' | 'cooling' | 'error';

export interface AttentionItem {
  file: AuthFileItem;
  kind: AttentionKind;
  message: string;
  /** Epoch ms when the proxy will try the credential again, if known. */
  retryAt: number | null;
  /** Number of models cooling down when only some models are blocked. */
  models: number;
}

export const KIND_LABEL: Record<AttentionKind, string> = {
  signin: 'Sign in required',
  quota: 'Quota exceeded',
  cooling: 'Cooling down',
  error: 'Error',
};

const REASON_TEXT: Record<string, string> = {
  quota: 'Model quota reached',
  credential_quota: 'Credential quota reached',
  cloudflare_challenge: 'Blocked by a Cloudflare challenge',
  invalid_grant: 'Refresh token rejected',
  unauthorized: 'Unauthorized',
  payment_required: 'Payment required',
  not_found: 'Not found',
  model_not_supported: 'Model not supported',
  transient_error: 'Transient upstream error',
};

/** status_message is often a raw upstream JSON body; pull the human part out of it. */
function readMessage(raw: string | undefined): string {
  const text = (raw ?? '').trim();
  if (!text.startsWith('{')) return text;
  try {
    const body = JSON.parse(text) as { error?: { message?: unknown } | string; message?: unknown };
    const inner = typeof body.error === 'object' ? body.error?.message : body.error;
    const message = inner ?? body.message;
    return typeof message === 'string' ? message : text;
  } catch {
    return text;
  }
}

/**
 * Active cooldowns. remaining_seconds is measured by the server; anchoring it to when the list
 * was received keeps a skewed local clock from shifting the countdown.
 */
function activeCooldowns(file: AuthFileItem, now: number) {
  const snapshot = file.cooldownSnapshot;
  if (!snapshot?.records) return [];
  return snapshot.records
    .map((record) => ({ record, retryAt: snapshot.receivedAtMs + record.remainingSeconds * 1000 }))
    .filter((c) => c.retryAt > now);
}

export function attentionFor(file: AuthFileItem, now: number): AttentionItem | null {
  if (file.disabled) return null;
  const cooldowns = activeCooldowns(file, now);
  const credentialWide = cooldowns.filter((c) => c.record.scope === 'credential');
  const leading = credentialWide.length ? credentialWide : cooldowns;
  const earliest = leading.length ? Math.min(...leading.map((c) => c.retryAt)) : null;
  const nextRetry = parseTimestampMs(file.next_retry_after);
  const retryAt = earliest ?? (Number.isFinite(nextRetry) && nextRetry > now ? nextRetry : null);
  const statusMessage = readMessage(file.statusMessage);
  const reason = leading[0]?.record.reason;
  const message = statusMessage || (reason ? (REASON_TEXT[reason] ?? reason) : '');
  const models = credentialWide.length ? 0 : cooldowns.length;

  const recovery = file.recovery;
  if (recovery?.requiresSignIn === true || recovery?.action === 'sign_in') {
    const expired = recovery.renewal === 'expired_sign_in_required';
    return { file, kind: 'signin', message: message || (expired ? 'Sign-in expired' : 'Sign in again'), retryAt: null, models: 0 };
  }
  const failing = file.status === 'error' || file.unavailable === true;
  if (cooldowns.some((c) => c.record.reason.includes('quota')) || (failing && /usage_limit|quota/i.test(file.statusMessage ?? ''))) {
    return { file, kind: 'quota', message, retryAt, models };
  }
  if (cooldowns.length) return { file, kind: 'cooling', message, retryAt, models };
  if (failing) {
    return { file, kind: 'error', message: message || 'Unavailable', retryAt, models: 0 };
  }
  return null;
}

const ORDER: Record<AttentionKind, number> = { signin: 0, error: 1, quota: 2, cooling: 3 };

export function attentionList(files: AuthFileItem[], now: number): AttentionItem[] {
  return files
    .map((file) => attentionFor(file, now))
    .filter((item): item is AttentionItem => item !== null)
    .sort((a, b) => ORDER[a.kind] - ORDER[b.kind] || (a.retryAt ?? Infinity) - (b.retryAt ?? Infinity));
}

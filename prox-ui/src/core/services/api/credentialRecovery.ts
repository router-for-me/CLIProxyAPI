import type { AuthFileItem, CredentialRecovery } from '@/types/authFile';
import { isRecord } from '@/utils/helpers';
import { apiClient } from './client';
import type { OAuthStartResponse } from './oauth';

/**
 * Only the sign-in verdict is read. v8 also reports stages, verification and adoption flags
 * for every credential; the UI does not act on them, so they are not carried.
 */
export function normalizeCredentialRecovery(raw: unknown): CredentialRecovery | undefined {
  if (!isRecord(raw)) return undefined;
  const text = (key: string) =>
    typeof raw[key] === 'string' ? raw[key].trim() || undefined : undefined;
  const recovery: CredentialRecovery = {
    requiresSignIn: typeof raw.requires_sign_in === 'boolean' ? raw.requires_sign_in : undefined,
    action: text('next_action'),
    renewal: text('renewal_state'),
  };
  return Object.values(recovery).some((value) => value !== undefined) ? recovery : undefined;
}

export function captureCredentialRecovery(
  file: Pick<AuthFileItem, 'name' | 'authIndex'>,
  isCurrent: () => boolean
) {
  const client = apiClient.captureConnection(isCurrent);
  const name = file.name.trim();
  if (!name) throw new TypeError('Missing credential name');
  const index = String(file.authIndex ?? '').trim();
  const target = { name, ...(index ? { auth_index: index } : {}) };
  return {
    // Leave provider selection to the backend: multi-entry plugins and Kimi domains may
    // use a different login provider than the credential's display type. The backend binds
    // the session to this credential, rejects a different account and updates it in place.
    start: () => client.post<OAuthStartResponse>('/oauth/auth-url', { ...target, is_webui: true }),
    status: async (state: string, signal: AbortSignal) => {
      const res = await client.get<{ status: string; error?: string; adoption_error?: string }>(
        '/oauth/status',
        { params: { state }, signal }
      );
      // Saved but not loaded by the proxy is still a failure the operator must see.
      return { status: res.status, error: res.error || res.adoption_error };
    },
    callback: (redirectUrl: string, signal: AbortSignal) =>
      client.post('/oauth/callback', { redirect_url: redirectUrl }, { signal }),
    cancel: (state: string) => client.delete('/oauth/session', { params: { state } }),
  };
}

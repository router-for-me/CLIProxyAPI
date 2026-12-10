import { useCallback, useEffect, useRef, useState } from 'react';
import { oauthApi } from '@/services/api';
import { useAuthStore } from '@/stores';
import { getErrorMessage, isRecord } from '@/utils/helpers';
import { notify } from '~/components/Toasts';
import { createOAuthAttempts, type OAuthAttempt } from './attempts';
import { resolveCallback } from './callback';
import { isInvalidProxyUrlError, planLoginProxy } from './loginProxy';
import type { OAuthProvider } from './providers';

export interface FlowState {
  status?: 'waiting' | 'success' | 'error';
  url?: string;
  userCode?: string;
  /** Server session id; present while the backend may still be waiting. */
  state?: string;
  error?: string;
  /** Login proxy used by this attempt (raw, memory only; mask before display). */
  proxyUrl?: string;
  cancelling?: boolean;
  callbackUrl?: string;
  callbackSubmitting?: boolean;
  callbackFeedback?: { tone: 'success' | 'error'; message: string };
}

export type FlowView = 'flow' | 'success' | 'failed' | 'idle';

/** A link on screen (or being generated) keeps the steps view, so a manual callback can still recover a failed poll. */
export const flowView = (state: FlowState): FlowView => {
  if (state.status === 'success') return 'success';
  if (state.url || state.status === 'waiting') return 'flow';
  if (state.status === 'error') return 'failed';
  return 'idle';
};

const POLL_INTERVAL_MS = 3000;
/** Consecutive failed status checks before a sign-in is reported as failed. */
const MAX_POLL_FAILURES = 5;
const SUCCESS_RESET_MS = 5000;
const PROXY_INVALID =
  'Invalid proxy URL. Use http, https, socks5 or socks5h with a host (socks5 needs a port), and no path or query.';

const errorStatus = (error: unknown) =>
  isRecord(error) && typeof error.status === 'number' ? error.status : undefined;

/**
 * One independent login attempt per provider: start → poll → ok/error, with manual callback
 * submission and cancellation. Invalidated attempts ignore responses that land late.
 */
export function useOAuthFlows(options: {
  providers: OAuthProvider[];
  /** True while this provider's dialog is open; errors are then shown inline instead of as toasts. */
  isFocused: (id: string) => boolean;
  onCredentialAdded: () => void;
}) {
  const { providers, isFocused, onCredentialAdded } = options;
  const [states, setStates] = useState<Record<string, FlowState>>({});
  const statesRef = useRef(states);
  useEffect(() => {
    statesRef.current = states;
  }, [states]);
  const [loginProxy, setLoginProxyValue] = useState('');
  const [proxyRejected, setProxyRejected] = useState<string | null>(null);
  const attempts = useRef(
    createOAuthAttempts({
      setTimeout: (fn, delay) => window.setTimeout(fn, delay),
      clearTimeout: (timer) => window.clearTimeout(timer),
    })
  );

  // A new connection (server, key or logout) invalidates everything; nothing is sent through the new one.
  useEffect(() => {
    const unsubscribe = useAuthStore.subscribe((current, previous) => {
      if (
        current.apiBase !== previous.apiBase ||
        current.managementKey !== previous.managementKey ||
        current.isAuthenticated !== previous.isAuthenticated
      ) {
        attempts.current.invalidateAll();
        setStates({});
        setLoginProxyValue('');
        setProxyRejected(null);
      }
    });
    const pending = attempts.current;
    return () => {
      unsubscribe();
      pending.invalidateAll();
    };
  }, []);

  const nameOf = (id: string) => providers.find((p) => p.id === id)?.name ?? id;
  const update = (id: string, next: Partial<FlowState>) =>
    setStates((prev) => ({ ...prev, [id]: { ...prev[id], ...next } }));
  const reset = (id: string) => {
    attempts.current.get(id)?.invalidate();
    setStates((prev) => ({ ...prev, [id]: {} }));
  };
  const notifyUnfocused = (id: string, message: string, type: 'success' | 'error') => {
    if (!isFocused(id)) notify(message, type);
  };

  const complete = (id: string) => {
    const attempt = attempts.current.begin(id);
    setStates((prev) => ({ ...prev, [id]: { status: 'success' } }));
    notify(`${nameOf(id)} credential added`, 'success');
    onCredentialAdded();
    // In the background the row shows "Added" briefly; an open dialog keeps its success view until closed.
    attempt.schedule(() => {
      if (!isFocused(id)) reset(id);
    }, SUCCESS_RESET_MS);
  };

  const poll = (id: string, state: string, attempt: OAuthAttempt) => {
    // A failed status check leaves the server session alive, so a blip must not end the sign-in.
    let failures = 0;
    attempt.poll(
      () => oauthApi.getAuthStatus(state, attempt.signal),
      (res) => {
        failures = 0;
        if (res.status === 'ok') complete(id);
        else if (res.status === 'error') {
          // The session is over: it cannot accept a callback or a cancel any more.
          attempt.invalidate();
          update(id, {
            status: 'error',
            error: res.error || 'Authorization failed',
            url: undefined,
            userCode: undefined,
            state: undefined,
            callbackFeedback: undefined,
          });
          notifyUnfocused(id, `${nameOf(id)} sign-in failed${res.error ? `: ${res.error}` : ''}`, 'error');
        }
        return res.status === 'wait';
      },
      (error) => {
        if (++failures < MAX_POLL_FAILURES) return true;
        const message = getErrorMessage(error, 'Status check failed');
        update(id, { status: 'error', error: message });
        notifyUnfocused(id, `${nameOf(id)} status check failed: ${message}`, 'error');
        return false;
      },
      POLL_INTERVAL_MS
    );
  };

  const start = async (id: string) => {
    const previous = statesRef.current[id];
    // Devin keeps one server session; it must be cancelled explicitly before a new one starts.
    if (id === 'devin' && previous?.state) return;
    if (previous?.state && previous.status !== 'success') {
      void oauthApi.cancelSession(previous.state).catch(() => {});
    }
    const attempt = attempts.current.begin(id);
    const plan = planLoginProxy(loginProxy);
    const proxyUrl = plan.kind === 'proxy' ? plan.url : undefined;
    if (plan.kind === 'invalid') {
      // Never fall back to a login without the requested proxy.
      setProxyRejected(loginProxy.trim());
      setStates((prev) => ({ ...prev, [id]: { status: 'error', error: PROXY_INVALID } }));
      notifyUnfocused(id, PROXY_INVALID, 'error');
      return;
    }
    setStates((prev) => ({ ...prev, [id]: { status: 'waiting', proxyUrl } }));
    try {
      const res = await oauthApi.startAuth(id, attempt.signal, proxyUrl ? { proxyUrl } : undefined);
      if (!attempt.isCurrent()) return;
      if (!res.state) {
        update(id, { status: 'error', error: 'The server did not return a login state.' });
        return;
      }
      update(id, { url: res.url, userCode: res.user_code, state: res.state });
      poll(id, res.state, attempt);
    } catch (error) {
      if (!attempt.isCurrent()) return;
      const rejected = proxyUrl !== undefined && isInvalidProxyUrlError(error);
      if (rejected) setProxyRejected(proxyUrl);
      const message = rejected ? PROXY_INVALID : getErrorMessage(error, 'Could not start sign-in');
      update(id, { status: 'error', error: message });
      notifyUnfocused(id, `Could not start ${nameOf(id)} sign-in: ${message}`, 'error');
    }
  };

  const cancel = async (id: string) => {
    const current = statesRef.current[id];
    if (current?.cancelling) return;
    if (!current?.state) {
      // Still generating the link: drop the attempt; the server session expires on its own.
      reset(id);
      return;
    }
    const { state } = current;
    // Replace the attempt first so late polls cannot overwrite the cancellation.
    const attempt = attempts.current.begin(id);
    update(id, { cancelling: true, callbackSubmitting: false, callbackFeedback: undefined });
    try {
      const res = await oauthApi.cancelSession(state, attempt.signal);
      if (!attempt.isCurrent()) return;
      if (res.cancelled) {
        reset(id);
        notify(`${nameOf(id)} sign-in cancelled`, 'info');
        return;
      }
      // cancelled=false: the session already completed or expired. Read its real status.
    } catch (error) {
      if (!attempt.isCurrent()) return;
      notify(`Could not cancel: ${getErrorMessage(error, 'request failed')}`, 'error');
    }
    update(id, { cancelling: false, status: 'waiting', error: undefined });
    poll(id, state, attempt);
  };

  const setCallback = (id: string, value: string) =>
    update(id, { callbackUrl: value, callbackFeedback: undefined });

  const submitCallback = async (id: string) => {
    const attempt = attempts.current.get(id);
    const current = statesRef.current[id];
    if (!attempt?.isCurrent() || !current?.state || current.cancelling) return;
    const resolved = resolveCallback(id, current.callbackUrl ?? '', current.state);
    if (!resolved.ok) {
      update(id, { callbackFeedback: { tone: 'error', message: resolved.error } });
      return;
    }
    update(id, { callbackSubmitting: true, callbackFeedback: undefined });
    try {
      await oauthApi.submitCallback(id, resolved.url, attempt.signal);
      if (!attempt.isCurrent()) return;
      update(id, {
        callbackSubmitting: false,
        callbackFeedback: { tone: 'success', message: 'Callback submitted. Waiting for authorization…' },
      });
      // A failed status request may have stopped polling; resume it so the result shows up.
      if (!attempt.isPolling()) {
        update(id, { status: 'waiting', error: undefined });
        poll(id, current.state, attempt);
      }
    } catch (error) {
      if (!attempt.isCurrent()) return;
      const message =
        errorStatus(error) === 404
          ? 'This backend does not accept callbacks. Update CLI Proxy API or check the connection.'
          : getErrorMessage(error, 'Callback submission failed');
      update(id, { callbackSubmitting: false, callbackFeedback: { tone: 'error', message } });
    }
  };

  /** Closing the dialog after success returns the row to its idle state. */
  const dismiss = (id: string) => {
    if (statesRef.current[id]?.status === 'success') reset(id);
  };

  const setLoginProxy = useCallback((value: string) => {
    setLoginProxyValue(value);
    if (!value.trim()) setProxyRejected(null);
  }, []);

  return {
    states,
    start,
    cancel,
    setCallback,
    submitCallback,
    dismiss,
    loginProxy,
    setLoginProxy,
    proxyRejected,
  };
}

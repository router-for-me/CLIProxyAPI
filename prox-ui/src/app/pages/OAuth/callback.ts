/**
 * Manual callback input → the redirect_url sent to `POST /oauth/callback`.
 * Ported from the original dashboard (features/oauth/callbackUrl.ts, devinOAuth.ts, siwcBinding.ts).
 */

export const XAI_CALLBACK_URL = 'http://127.0.0.1:56121/callback';
export const SIWC_CALLBACK_URL = 'http://127.0.0.1:1455/auth/callback';

// Only http(s): text like `code: xyz` parses as a URL too (`code:` is a valid scheme).
const isAbsoluteHttpUrl = (value: string): boolean => {
  try {
    return ['http:', 'https:'].includes(new URL(value).protocol);
  } catch {
    return false;
  }
};

const readQueryLike = (value: string) => {
  const queryStart = value.indexOf('?');
  const hashStart = value.indexOf('#');
  const raw =
    queryStart >= 0 ? value.slice(queryStart + 1) : hashStart >= 0 ? value.slice(hashStart + 1) : value;
  if (!/(^|[&#?])(code|state|error)=/i.test(raw)) return null;
  return new URLSearchParams(raw.replace(/^[?#]/, ''));
};

/** Grok sometimes only shows a code on the page; rebuild the loopback callback from it and the login state. */
function buildXaiCallbackUrl(input: string, state?: string): string | null {
  if (isAbsoluteHttpUrl(input)) return input;
  const url = new URL(XAI_CALLBACK_URL);
  const params = readQueryLike(input);
  if (params) {
    const callbackState = params.get('state')?.trim() || state?.trim();
    if (!callbackState) return null;
    url.searchParams.set('state', callbackState);
    for (const key of ['code', 'error', 'error_description']) {
      const value = params.get(key)?.trim();
      if (value) url.searchParams.set(key, value);
    }
    return url.toString();
  }
  const code = (input.match(/\bcode\s*[:=]\s*([^\s&]+)/i)?.[1] ?? input).trim();
  if (!code || !state?.trim()) return null;
  url.searchParams.set('code', code);
  url.searchParams.set('state', state.trim());
  return url.toString();
}

/** Devin: never infer a state; the pasted URL must be this attempt's complete redirect. */
function devinCallbackError(input: string, expectedState?: string): string | null {
  let url: URL;
  try {
    url = new URL(input);
  } catch {
    return 'Paste the complete http/https callback URL containing state and an authorization code or error.';
  }
  const params = url.searchParams;
  if (
    !['http:', 'https:'].includes(url.protocol) ||
    params.getAll('state').length !== 1 ||
    !params.get('state')?.trim() ||
    !['code', 'error', 'error_description'].some((key) => params.get(key)?.trim())
  ) {
    return 'Paste the complete http/https callback URL containing state and an authorization code or error.';
  }
  if (!expectedState || params.get('state') !== expectedState) {
    return 'This callback belongs to a different Devin login. Use the final URL from this attempt.';
  }
  return null;
}

export type CallbackResolution = { ok: true; url: string } | { ok: false; error: string };

export function resolveCallback(provider: string, raw: string, state?: string): CallbackResolution {
  const input = raw.trim();
  if (!input) {
    return {
      ok: false,
      error: provider === 'xai' ? 'Paste the code shown by Grok or the full callback URL.' : 'Paste the full redirect URL first.',
    };
  }
  if (provider === 'devin') {
    const error = devinCallbackError(input, state);
    return error ? { ok: false, error } : { ok: true, url: input };
  }
  if (provider === 'xai') {
    const url = buildXaiCallbackUrl(input, state);
    return url ? { ok: true, url } : { ok: false, error: 'Missing the state for this xAI login. Start over, then submit the code.' };
  }
  return { ok: true, url: input };
}

/** SIWC: validate the fixed redirect URI without rewriting the pasted callback. */
export function isSiwcCallbackValid(value: string, state: string): boolean {
  try {
    const raw = value.trim();
    const url = new URL(raw);
    const params = url.searchParams;
    const get = (key: string) => params.get(key)?.trim();
    return Boolean(
      state &&
        raw.split('?')[0] === SIWC_CALLBACK_URL &&
        !url.hash &&
        ['state', 'code', 'client_id', 'error'].every((key) => params.getAll(key).length <= 1) &&
        get('state') === state &&
        (get('error') || (get('code') && get('client_id')))
    );
  } catch {
    return false;
  }
}

/** Split an auth URL into host + rest so the host can be highlighted for the user to check. */
export function splitAuthUrl(url: string): { host: string; rest: string } {
  try {
    const { host } = new URL(url);
    if (!host) return { host: '', rest: url };
    const end = url.indexOf(host) + host.length;
    return { host, rest: url.slice(end) };
  } catch {
    return { host: '', rest: url };
  }
}

import { useEffect, useId, useRef, useState } from 'react';
import { captureSiwcBindingApi, oauthApi, type SiwcBindResponse } from '@/services/api';
import type { AuthFileItem } from '@/types';
import { Badge, Button, Modal, Spinner, cx } from '~/components/ui';
import { notify } from '~/components/Toasts';
import { fmtDateTime } from '~/lib/format';
import { createOAuthAttempts, type OAuthAttempt } from './attempts';
import { createBindSessions, type BindSession } from './bindSessions';
import { isSiwcCallbackValid, SIWC_CALLBACK_URL } from './callback';
import { Alert, AuthLink, CallbackForm, FlowTitle, Note, StatusBar, Step, Steps, SuccessView } from './FlowParts';
import s from './Flow.module.css';

type Phase = 'pick' | 'starting' | 'wait' | 'ok' | 'error' | 'unsupported' | 'expired';

const PHASE_ERROR: Partial<Record<Phase, string>> = {
  error: 'Binding failed. Start over to try again.',
  unsupported: 'This backend does not support SIWC binding.',
  expired: 'The binding session expired. Start over to try again.',
};

const isRuntimeOnly = (file: AuthFileItem) => {
  const raw = file['runtime_only'] ?? file.runtimeOnly;
  return typeof raw === 'string' ? raw.trim().toLowerCase() === 'true' : raw === true;
};

/** Codex credentials that can receive a SIWC binding, sorted by name. */
export const siwcTargets = (files: AuthFileItem[] | null) =>
  (files ?? [])
    .filter(
      (file) =>
        file.siwcBindSupported === true &&
        !isRuntimeOnly(file) &&
        String(file.type ?? file.provider ?? '').toLowerCase() === 'codex'
    )
    .sort((a, b) => a.name.localeCompare(b.name, undefined, { numeric: true }));

const identity = (file: AuthFileItem) => file.email?.trim() || file.name.replace(/\.json$/i, '');

function SiwcBadge({ file }: { file: AuthFileItem }) {
  const status =
    file.siwcStatus === 'valid'
      ? 'active'
      : file.siwcStatus === 'invalid'
        ? 'invalid'
        : file.siwcStatus === undefined && file.useSiwc && file.siwcBound
          ? 'active'
          : file.siwcBound
            ? 'bound'
            : 'unbound';
  if (status === 'active') return <Badge tone="success">Active</Badge>;
  if (status === 'invalid') return <Badge tone="danger">Invalid</Badge>;
  if (status === 'bound') return <Badge>Bound · inactive</Badge>;
  return <Badge>Not bound</Badge>;
}

interface Session {
  attempt: OAuthAttempt;
  bind: BindSession<SiwcBindResponse>;
  /** Server state once the start returns. */
  state: string;
}

/** Shared by every open of the modal: a reopened modal also waits for the last cancel. */
const bindSessions = createBindSessions();

/**
 * Bind SIWC (Sign in with ChatGPT) to an existing Codex credential:
 * pick target → `POST /oauth/siwc/bind` → authorize → poll `/oauth/status`, optional manual callback.
 * Closing cancels a pending server session (`DELETE /oauth/session`) through the same connection.
 */
export function SiwcModal({
  credentials,
  credentialsError,
  onClose,
  onBound,
  onViewCredentials,
}: {
  credentials: AuthFileItem[] | null;
  credentialsError: string | null;
  onClose: () => void;
  onBound: () => void;
  onViewCredentials: () => void;
}) {
  const targets = credentials ? siwcTargets(credentials) : null;
  const groupName = useId();
  const callbackId = useId();
  const [name, setName] = useState('');
  const [phase, setPhase] = useState<Phase>('pick');
  const [url, setUrl] = useState<string>();
  const [callback, setCallback] = useState('');
  const [feedback, setFeedback] = useState<{ tone: 'success' | 'error'; message: string }>();
  const [submitting, setSubmitting] = useState(false);
  const session = useRef<Session | null>(null);
  const selectedName = name || (targets?.length === 1 ? targets[0].name : '');
  const selected = targets?.find((file) => file.name === selectedName);

  const endSession = () => {
    const current = session.current;
    if (!current) return;
    session.current = null;
    current.attempt.invalidate();
    current.bind.end();
  };
  useEffect(() => endSession, []);

  const start = async () => {
    if (!selectedName) return;
    endSession();
    const attempt = createOAuthAttempts({
      setTimeout: (fn, delay) => window.setTimeout(fn, delay),
      clearTimeout: (timer) => window.clearTimeout(timer),
    }).begin(selectedName);
    const api = captureSiwcBindingApi();
    // Starts once the previous session has returned and been cancelled on the server.
    const bind = bindSessions.begin({ start: () => api.start(selectedName), cancel: api.cancel });
    const current: Session = { attempt, bind, state: '' };
    session.current = current;
    setPhase('starting');
    setUrl(undefined);
    setCallback('');
    setFeedback(undefined);
    let res: SiwcBindResponse | null;
    try {
      // Never aborted: a late response is needed to cancel the server session it created.
      res = await bind.response;
    } catch (error) {
      if (!bind.isOpen()) return;
      const status = typeof error === 'object' && error && 'status' in error ? error.status : undefined;
      setPhase(status === 404 ? 'unsupported' : 'error');
      return;
    }
    if (!res) return;
    current.state = res.state;
    let validUrl = false;
    try {
      validUrl = ['https:', 'http:'].includes(new URL(res.url).protocol);
    } catch {
      validUrl = false;
    }
    if (res.status !== 'ok' || res.flow !== 'siwc_bind' || !res.state || !validUrl || !(res.expires_in > 0)) {
      setPhase('error');
      return;
    }
    setUrl(res.url);
    setPhase('wait');
    const expiresAt = Date.now() + res.expires_in * 1000;
    // A failed status check leaves the server session alive; give up only after several in a row.
    let failures = 0;
    attempt.poll<{ status: 'wait' | 'ok' | 'error' | 'expired' }>(
      () =>
        Date.now() >= expiresAt
          ? Promise.resolve({ status: 'expired' as const })
          : oauthApi.getAuthStatus(res.state, attempt.signal),
      (result) => {
        failures = 0;
        setPhase(result.status);
        if (result.status === 'ok') {
          bind.complete();
          notify('SIWC bound', 'success');
          onBound();
        }
        return result.status === 'wait';
      },
      () => {
        if (++failures < 5) return true;
        setPhase('error');
        return false;
      },
      2000
    );
  };

  const submit = async () => {
    const current = session.current;
    if (!current?.state || phase !== 'wait' || submitting) return;
    if (!isSiwcCallbackValid(callback, current.state)) {
      setFeedback({
        tone: 'error',
        message: 'Incomplete URL: it needs the matching state plus code and client_id (or an OAuth error).',
      });
      return;
    }
    setSubmitting(true);
    setFeedback(undefined);
    try {
      await oauthApi.submitCallback('codex', callback, current.attempt.signal);
      if (current.attempt.isCurrent())
        setFeedback({ tone: 'success', message: 'Callback submitted. Waiting for confirmation…' });
    } catch {
      if (current.attempt.isCurrent())
        setFeedback({ tone: 'error', message: 'Callback submission failed. Check the URL and try again.' });
    } finally {
      if (current.attempt.isCurrent()) setSubmitting(false);
    }
  };

  const close = () => {
    endSession();
    onClose();
  };

  const restart = () => {
    endSession();
    setPhase('pick');
    setUrl(undefined);
    setCallback('');
    setFeedback(undefined);
    setSubmitting(false);
  };

  const inFlow = phase === 'starting' || phase === 'wait';
  const failure = PHASE_ERROR[phase];

  return (
    <Modal
      title={<FlowTitle icon={{ type: 'codex' }} title="Bind SIWC" caption="Codex · Browser" />}
      onClose={close}
      footer={
        inFlow ? (
          <StatusBar
            tone="waiting"
            generating={phase === 'starting'}
            label={phase === 'starting' ? 'Generating authorization link…' : 'Waiting for authorization…'}
          >
            <Button variant="ghost" size="sm" onClick={restart}>
              Cancel
            </Button>
          </StatusBar>
        ) : undefined
      }
    >
      {phase === 'ok' ? (
        <SuccessView title="SIWC bound" hint={selected && <>Bound to {identity(selected)}.</>}>
          <Button onClick={onViewCredentials}>View auth files</Button>
          <Button variant="primary" onClick={close}>
            Done
          </Button>
        </SuccessView>
      ) : phase === 'pick' ? (
        <div className={s.stack}>
          <Note>Choose a Codex credential. After you authorize in the browser, SIWC is bound to it.</Note>
          <fieldset className={s.picker}>
            <legend className={s.label}>Credential</legend>
            {credentialsError && !targets ? (
              <Alert>Could not load credentials: {credentialsError}</Alert>
            ) : !targets ? (
              <div className={s.pickerLoading}>
                <Spinner /> Loading credentials…
              </div>
            ) : targets.length === 0 ? (
              <p className={s.hint}>No Codex credential supports SIWC binding yet.</p>
            ) : (
              <div className={s.options}>
                {targets.map((file) => (
                  <label key={file.name} className={cx(s.option, file.name === selectedName && s.optionOn)}>
                    <input
                      type="radio"
                      name={groupName}
                      value={file.name}
                      checked={file.name === selectedName}
                      onChange={() => setName(file.name)}
                    />
                    <span className={s.optionText}>
                      <span className={s.optionName}>{identity(file)}</span>
                      {file.siwcExpiresAt && (
                        <span className={s.optionMeta}>Expires {fmtDateTime(Date.parse(file.siwcExpiresAt))}</span>
                      )}
                    </span>
                    <SiwcBadge file={file} />
                  </label>
                ))}
              </div>
            )}
          </fieldset>
          <div>
            <Button variant="primary" disabled={!selectedName} onClick={() => void start()}>
              Start authorization
            </Button>
          </div>
        </div>
      ) : (
        <div className={s.stack}>
          {selected && (
            <div className={s.summary}>
              <span className={s.summaryLabel}>Credential</span>
              <span className={s.optionName}>{identity(selected)}</span>
              <SiwcBadge file={selected} />
            </div>
          )}
          {failure ? (
            <>
              <Alert>{failure}</Alert>
              {phase !== 'unsupported' && (
                <div>
                  <Button variant="primary" onClick={restart}>
                    Start over
                  </Button>
                </div>
              )}
            </>
          ) : (
            <Steps>
              <Step title="Open the authorization page and sign in">
                <AuthLink url={url} />
              </Step>
              <Step title="Paste the callback URL" htmlFor={callbackId} aside={<span className={s.optional}>Optional</span>}>
                <p className={s.stepHint}>
                  After authorizing, the browser redirects to {SIWC_CALLBACK_URL}. If that page does not load, copy
                  the full URL from the address bar and paste it here.
                </p>
                <CallbackForm
                  id={callbackId}
                  value={callback}
                  placeholder={`${SIWC_CALLBACK_URL}?code=…&state=…`}
                  disabled={phase !== 'wait'}
                  submitting={submitting}
                  feedback={feedback}
                  onChange={(value) => {
                    setCallback(value);
                    if (feedback?.tone === 'error') setFeedback(undefined);
                  }}
                  onSubmit={() => void submit()}
                />
              </Step>
            </Steps>
          )}
        </div>
      )}
    </Modal>
  );
}

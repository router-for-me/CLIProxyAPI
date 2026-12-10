import { useId } from 'react';
import { Button, Modal, Spinner } from '~/components/ui';
import { maskProxyUrl } from './loginProxy';
import { FLOW_LABEL, type OAuthProvider } from './providers';
import { flowView, type FlowState } from './useOAuthFlows';
import {
  Alert,
  AuthLink,
  CallbackForm,
  CopyButton,
  FlowTitle,
  Note,
  StatusBar,
  Step,
  Steps,
  SuccessView,
} from './FlowParts';
import s from './Flow.module.css';

export interface FlowModalProps {
  provider: OAuthProvider;
  state: FlowState;
  onStart: () => void;
  onCancel: () => void;
  onCallbackChange: (value: string) => void;
  onCallbackSubmit: () => void;
  onViewCredentials: () => void;
  onClose: () => void;
}

const CALLBACK_COPY: Record<string, { title: string; hint: string; placeholder: string }> = {
  xai: {
    title: 'Paste the callback URL or code',
    hint: 'Grok may only show a code on the page. Paste it here and it is submitted as http://127.0.0.1:56121/callback?… for you.',
    placeholder: 'Code shown by Grok, or the full callback URL',
  },
  devin: {
    title: 'Paste the callback URL',
    hint: 'Remote server: copy the complete final URL ending in /devin/callback?… from the address bar, even if the page does not load. Keep its port, http/https, code and state unchanged.',
    placeholder: 'http://127.0.0.1:<port>/devin/callback?code=…&state=…',
  },
  default: {
    title: 'Paste the callback URL',
    hint: 'Remote browser: after the provider redirects to http://localhost:…, copy the full URL from the address bar and submit it here.',
    placeholder: 'http://localhost:1455/auth/callback?code=…&state=…',
  },
};

/** Runs one provider's sign-in: link (+ device code), optional manual callback, live status. */
export function FlowModal(props: FlowModalProps) {
  const { provider, state, onClose } = props;
  const view = flowView(state);
  return (
    <Modal
      title={
        <FlowTitle
          icon={provider.icon}
          title={`Sign in to ${provider.name}`}
          caption={provider.description ? `${FLOW_LABEL[provider.flow]} · ${provider.description}` : FLOW_LABEL[provider.flow]}
        />
      }
      onClose={onClose}
      footer={view === 'flow' ? <FlowFooter {...props} /> : undefined}
    >
      {view === 'success' ? (
        <SuccessView title={`${provider.name} credential added`}>
          <Button onClick={props.onViewCredentials}>View auth files</Button>
          <Button variant="primary" onClick={props.onStart}>
            Sign in another account
          </Button>
        </SuccessView>
      ) : view === 'flow' ? (
        <FlowSteps {...props} />
      ) : (
        <div className={s.stack}>
          {provider.note && <Note>{provider.note}</Note>}
          {view === 'failed' && <Alert>{state.error || 'Sign-in failed.'}</Alert>}
          <div>
            <Button variant="primary" onClick={props.onStart}>
              {view === 'failed' ? 'Start over' : `Sign in to ${provider.name}`}
            </Button>
          </div>
        </div>
      )}
    </Modal>
  );
}

function FlowSteps({ provider, state, onCallbackChange, onCallbackSubmit }: FlowModalProps) {
  const callbackId = useId();
  const copy = CALLBACK_COPY[provider.id] ?? CALLBACK_COPY.default;
  return (
    <div className={s.stack}>
      {provider.note && <Note>{provider.note}</Note>}
      {state.proxyUrl && (
        <p className={s.proxyNote}>
          Signing in through <code>{maskProxyUrl(state.proxyUrl)}</code>
        </p>
      )}
      <Steps>
        <Step title="Open the sign-in page and authorize">
          <AuthLink url={state.url} />
        </Step>
        {state.userCode && (
          <Step title="Enter this code on the sign-in page">
            <div className={s.codeRow}>
              <output className={s.code} aria-label="Device code">
                {state.userCode}
              </output>
              <CopyButton value={state.userCode} label="Copy code" />
            </div>
          </Step>
        )}
        {provider.manualCallback && (
          <Step title={copy.title} htmlFor={callbackId} aside={<span className={s.optional}>Optional</span>}>
            <p className={s.stepHint}>{copy.hint}</p>
            <CallbackForm
              id={callbackId}
              value={state.callbackUrl ?? ''}
              placeholder={copy.placeholder}
              disabled={!state.state || Boolean(state.cancelling)}
              submitting={Boolean(state.callbackSubmitting)}
              feedback={state.callbackFeedback}
              onChange={onCallbackChange}
              onSubmit={onCallbackSubmit}
            />
          </Step>
        )}
      </Steps>
    </div>
  );
}

function FlowFooter({ provider, state, onStart, onCancel }: FlowModalProps) {
  const failed = state.status === 'error';
  const generating = !failed && !state.url;
  // Devin keeps one server session: a pending one must be cancelled before starting over.
  const mustCancel = provider.id === 'devin' && Boolean(state.state);
  const label = generating
    ? 'Generating sign-in link…'
    : failed
      ? state.error || 'Status check failed'
      : state.cancelling
        ? 'Cancelling…'
        : 'Waiting for authorization. Closing this window will not stop it.';
  return (
    <StatusBar tone={failed ? 'error' : 'waiting'} generating={generating} label={label}>
      <Button variant="ghost" size="sm" onClick={onCancel} disabled={state.cancelling}>
        {state.cancelling && <Spinner size={12} />}
        Cancel
      </Button>
      {failed && !mustCancel && (
        <Button size="sm" onClick={onStart}>
          Start over
        </Button>
      )}
    </StatusBar>
  );
}

import { useMemo, useRef, useState, type ReactNode } from 'react';
import { useNavigate } from 'react-router-dom';
import { useCredentials } from '~/lib/credentials';
import { Badge, Button, PageHeader, Spinner, cx } from '~/components/ui';
import { FlowModal } from './FlowModal';
import { ProviderGlyph } from './FlowParts';
import { LoginProxyPanel } from './LoginProxy';
import { BUILTIN_PROVIDERS, FLOW_LABEL, countCredentials, usePluginProviders, type OAuthProvider } from './providers';
import { SiwcModal, siwcTargets } from './SiwcModal';
import { useOAuthFlows, type FlowState } from './useOAuthFlows';
import { VertexModal } from './VertexModal';
import s from './OAuthPage.module.css';

type Dialog = { kind: 'oauth'; id: string } | { kind: 'vertex' } | { kind: 'siwc' };

/** Focus id for the Vertex dialog; not an OAuth provider key. */
const VERTEX_FOCUS = '__vertex__';

/** OAuth login: one row per provider; a row opens a dialog that runs that provider's sign-in. */
export function OAuthPage() {
  const navigate = useNavigate();
  const credentials = useCredentials();
  const plugins = usePluginProviders();
  const providers = useMemo(() => [...BUILTIN_PROVIDERS, ...plugins], [plugins]);
  const counts = useMemo(() => countCredentials(credentials.data), [credentials.data]);
  const [dialog, setDialog] = useState<Dialog | null>(null);
  const focused = useRef<string | null>(null);
  const refreshCredentials = () => void credentials.refresh();

  const flows = useOAuthFlows({
    providers,
    isFocused: (id) => focused.current === id,
    onCredentialAdded: refreshCredentials,
  });

  const openProvider = (provider: OAuthProvider) => {
    focused.current = provider.id;
    setDialog({ kind: 'oauth', id: provider.id });
    // A running, failed or just-finished attempt is only reopened; otherwise sign-in starts at once.
    if (!flows.states[provider.id]?.status) void flows.start(provider.id);
  };
  const openOther = (kind: 'vertex' | 'siwc') => {
    focused.current = kind === 'vertex' ? VERTEX_FOCUS : null;
    setDialog({ kind });
  };
  const close = () => {
    if (dialog?.kind === 'oauth') flows.dismiss(dialog.id);
    focused.current = null;
    setDialog(null);
  };
  const viewCredentials = () => navigate('/auth-files');

  const countOf = (type: string): ReactNode => {
    if (!credentials.data) return credentials.loading ? <Spinner size={12} /> : '–';
    const count = counts.get(type) ?? 0;
    return <span className={cx(count === 0 && s.zero)}>{count}</span>;
  };

  const total = credentials.data?.length;
  const dialogProvider = dialog?.kind === 'oauth' ? providers.find((p) => p.id === dialog.id) : undefined;
  const siwcCount = credentials.data ? siwcTargets(credentials.data).length : null;

  return (
    <div>
      <PageHeader
        title="OAuth Login"
        meta={
          <>
            {providers.length} providers
            {total !== undefined && (
              <>
                <span className={s.dotSep}>·</span>
                {total} credentials
              </>
            )}
          </>
        }
      />

      {credentials.error && !credentials.data && (
        <p className={s.error} role="alert">
          Could not load credentials: {credentials.error}
        </p>
      )}

      <LoginProxyPanel value={flows.loginProxy} rejectedValue={flows.proxyRejected} onChange={flows.setLoginProxy} />

      <section className={s.section} aria-labelledby="oauth-providers">
        <div className={s.listHead}>
          <h2 id="oauth-providers" className={s.sectionTitle}>
            Providers
          </h2>
          <span className={s.colLabel}>Method</span>
          <span className={cx(s.colLabel, s.num)}>Credentials</span>
          <span />
        </div>
        <ul className={s.list}>
          {providers.map((provider) => (
            <Row
              key={provider.id}
              icon={<ProviderGlyph icon={provider.icon} size={20} />}
              name={provider.name}
              description={provider.description}
              method={FLOW_LABEL[provider.flow]}
              count={countOf(provider.credentialType)}
              status={<FlowBadge state={flows.states[provider.id]} />}
              action={
                <Button size="sm" onClick={() => openProvider(provider)}>
                  {flows.states[provider.id]?.status === 'waiting' ? 'Resume' : 'Sign in'}
                </Button>
              }
            />
          ))}
        </ul>
      </section>

      <section className={s.section} aria-labelledby="oauth-other">
        <div className={s.listHead}>
          <h2 id="oauth-other" className={s.sectionTitle}>
            Other methods
          </h2>
        </div>
        <ul className={s.list}>
          <Row
            icon={<ProviderGlyph icon={{ type: 'vertex' }} size={20} />}
            name="Vertex AI"
            description="Import a Google Cloud service account key"
            method="Key file"
            count={countOf('vertex')}
            action={
              <Button size="sm" onClick={() => openOther('vertex')}>
                Import
              </Button>
            }
          />
          <Row
            icon={<ProviderGlyph icon={{ type: 'codex' }} size={20} />}
            name="Bind SIWC"
            description="Attach Sign in with ChatGPT to a Codex credential"
            method="Browser"
            count={
              siwcCount === null ? (
                countOf('codex')
              ) : (
                <span className={cx(siwcCount === 0 && s.zero)} title="Codex credentials that support binding">
                  {siwcCount}
                </span>
              )
            }
            action={
              <Button size="sm" onClick={() => openOther('siwc')}>
                Bind
              </Button>
            }
          />
        </ul>
      </section>

      {dialogProvider && (
        <FlowModal
          provider={dialogProvider}
          state={flows.states[dialogProvider.id] ?? {}}
          onStart={() => void flows.start(dialogProvider.id)}
          onCancel={() => void flows.cancel(dialogProvider.id)}
          onCallbackChange={(value) => flows.setCallback(dialogProvider.id, value)}
          onCallbackSubmit={() => void flows.submitCallback(dialogProvider.id)}
          onViewCredentials={viewCredentials}
          onClose={close}
        />
      )}
      {dialog?.kind === 'vertex' && (
        <VertexModal onClose={close} onImported={refreshCredentials} onViewCredentials={viewCredentials} />
      )}
      {dialog?.kind === 'siwc' && (
        <SiwcModal
          credentials={credentials.data}
          credentialsError={credentials.error}
          onClose={close}
          onBound={refreshCredentials}
          onViewCredentials={viewCredentials}
        />
      )}
    </div>
  );
}

function Row({
  icon,
  name,
  description,
  method,
  count,
  status,
  action,
}: {
  icon: ReactNode;
  name: string;
  description: string;
  method: string;
  count: ReactNode;
  status?: ReactNode;
  action: ReactNode;
}) {
  return (
    <li className={s.row}>
      <div className={s.identity}>
        <span className={s.glyph}>{icon}</span>
        <span className={s.text}>
          <span className={s.name}>{name}</span>
          <span className={s.description}>{description}</span>
        </span>
      </div>
      <span className={s.method}>{method}</span>
      <span className={cx(s.count, s.num)}>{count}</span>
      <div className={s.actions}>
        {status}
        {action}
      </div>
    </li>
  );
}

/** Background progress of a sign-in whose dialog may be closed. */
function FlowBadge({ state }: { state?: FlowState }) {
  if (state?.status === 'waiting') {
    return (
      <span className={s.waiting}>
        <span className={s.pulse} />
        Waiting
      </span>
    );
  }
  if (state?.status === 'success') return <Badge tone="success">Added</Badge>;
  if (state?.status === 'error') return <Badge tone="danger">Failed</Badge>;
  return null;
}

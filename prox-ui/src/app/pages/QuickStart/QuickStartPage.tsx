import { useState, type ReactNode } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { useAuthStore } from '@/stores';
import { detectApiBaseFromLocation, normalizeApiBase } from '@/utils/connection';
import { Icon } from '~/components/Icon';
import { ProviderIcon } from '~/components/providers';
import { notify } from '~/components/Toasts';
import { Button, Dropdown, PageHeader, Spinner, cx } from '~/components/ui';
import { maskKey, useProviderConfig } from '../Providers/model';
import { claudeEnv, codexConfig, codexEnv } from './snippets';
import s from './QuickStartPage.module.css';

const copy = async (text: string, what: string) => {
  try {
    await navigator.clipboard.writeText(text);
    notify(`${what} copied`, 'success');
  } catch {
    notify('Could not copy to the clipboard', 'error');
  }
};

/** Placeholder used in snippets when the server has no client keys yet. */
const NO_KEY = '<your-api-key>';

export function QuickStartPage() {
  const navigate = useNavigate();
  const apiBase = useAuthStore((st) => st.apiBase);
  const base = normalizeApiBase(apiBase || detectApiBaseFromLocation());
  const config = useProviderConfig();
  const keys = config.data?.apiKeys ?? [];
  const [picked, setPicked] = useState(0);
  const [showKeys, setShowKeys] = useState(false);
  const index = picked < keys.length ? picked : 0;
  const key = keys[index] ?? NO_KEY;
  const shown = keys.length && !showKeys ? maskKey(key) : key;

  return (
    <div>
      <PageHeader
        title="Quick Start"
        meta="Point your coding tools at this proxy"
        actions={
          <>
            {keys.length > 1 && (
              <Dropdown
                label="Snippets use"
                value={String(index)}
                onChange={(v) => setPicked(Number(v))}
                options={keys.map((k, i) => ({ value: String(i), label: showKeys ? k : maskKey(k) }))}
              />
            )}
            {keys.length > 0 && (
              <Button icon={showKeys ? 'eyeOff' : 'eye'} onClick={() => setShowKeys((v) => !v)}>
                {showKeys ? 'Hide keys' : 'Show keys'}
              </Button>
            )}
            <Button variant="primary" icon="user" onClick={() => navigate('/oauth')}>
              Sign in an account
            </Button>
          </>
        }
      />

      <div className={s.stack}>
        <Section title="Server" description="Clients talk to this address. Every request needs one of the client API keys.">
          <dl className={s.facts}>
            <Fact label="Base URL">
              <code className={s.value}>{base}</code>
              <CopyButton label="Copy base URL" onClick={() => void copy(base, 'Base URL')} />
            </Fact>
            <Fact label="OpenAI endpoint">
              <code className={s.value}>{base}/v1</code>
              <CopyButton label="Copy OpenAI endpoint" onClick={() => void copy(`${base}/v1`, 'Endpoint')} />
            </Fact>
            <Fact label="API keys">
              {!config.data && config.loading ? (
                <Spinner />
              ) : config.error ? (
                <span className={s.error}>Could not load the config: {config.error}</span>
              ) : keys.length === 0 ? (
                <span className={s.muted}>
                  None yet. Add one under <code>access.api-keys</code> in the{' '}
                  <Link to="/config" className={s.link}>
                    Config Panel
                  </Link>
                  .
                </span>
              ) : (
                <ul className={s.keys}>
                  {keys.map((k, i) => (
                    <li key={i} className={s.keyRow}>
                      <code className={s.value}>{showKeys ? k : maskKey(k)}</code>
                      <CopyButton label="Copy API key" onClick={() => void copy(k, 'API key')} />
                    </li>
                  ))}
                </ul>
              )}
            </Fact>
          </dl>
        </Section>

        <Section
          icon={<ProviderIcon type="codex" size={18} />}
          title="Codex CLI"
          description={
            <>
              Add this to <code>~/.codex/config.toml</code>, then export the key in your shell profile.
            </>
          }
        >
          <Snippet label="config.toml" text={codexConfig(base)} />
          <Snippet label="Shell" text={codexEnv(shown)} copyText={codexEnv(key)} />
        </Section>

        <Section
          icon={<ProviderIcon type="claude" size={18} />}
          title="Claude Code"
          description={
            <>
              Set these before starting <code>claude</code>, or add them to the <code>env</code> block of{' '}
              <code>~/.claude/settings.json</code>.
            </>
          }
        >
          <Snippet label="Shell" text={claudeEnv(base, shown)} copyText={claudeEnv(base, key)} />
        </Section>

        <Section title="Add capacity" description="The proxy pools every account and key you connect.">
          <div className={s.next}>
            <NextLink
              to="/oauth"
              icon="user"
              title="OAuth Login"
              body="Sign in with Claude, ChatGPT, Gemini and other subscriptions."
            />
            <NextLink
              to="/ai-providers"
              icon="providers"
              title="AI Providers"
              body="Add API keys or any OpenAI-compatible endpoint."
            />
          </div>
        </Section>
      </div>
    </div>
  );
}

function Section({
  icon,
  title,
  description,
  children,
}: {
  icon?: ReactNode;
  title: string;
  description: ReactNode;
  children: ReactNode;
}) {
  return (
    <section className={s.section}>
      <div className={s.aside}>
        <h2 className={s.title}>
          {icon}
          {title}
        </h2>
        <p className={s.description}>{description}</p>
      </div>
      <div className={s.content}>{children}</div>
    </section>
  );
}

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className={s.fact}>
      <dt>{label}</dt>
      <dd>{children}</dd>
    </div>
  );
}

function CopyButton({ label, onClick, className }: { label: string; onClick: () => void; className?: string }) {
  return (
    <button type="button" className={cx(s.copy, className)} aria-label={label} title={label} onClick={onClick}>
      <Icon name="copy" size={14} />
    </button>
  );
}

function Snippet({ label, text, copyText = text }: { label: string; text: string; copyText?: string }) {
  return (
    <div className={s.snippet}>
      <div className={s.snippetHead}>
        <span>{label}</span>
        <CopyButton label={`Copy ${label}`} onClick={() => void copy(copyText, label)} />
      </div>
      <pre className={s.code}>{text}</pre>
    </div>
  );
}

function NextLink({
  to,
  icon,
  title,
  body,
}: {
  to: string;
  icon: 'user' | 'providers';
  title: string;
  body: string;
}) {
  return (
    <Link to={to} className={s.nextLink}>
      <Icon name={icon} size={18} className={s.nextIcon} />
      <span className={s.nextText}>
        <span className={s.nextTitle}>{title}</span>
        <span className={s.muted}>{body}</span>
      </span>
      <Icon name="chevronRight" size={16} className={s.nextIcon} />
    </Link>
  );
}

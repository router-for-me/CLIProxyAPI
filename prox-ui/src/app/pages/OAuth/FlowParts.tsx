import { useEffect, useState, type ReactNode } from 'react';
import { Button, Spinner, cx } from '~/components/ui';
import { Icon } from '~/components/Icon';
import { ProviderIcon } from '~/components/providers';
import { splitAuthUrl } from './callback';
import type { OAuthProvider } from './providers';
import s from './Flow.module.css';

export function ProviderGlyph({ icon, size = 18 }: { icon: OAuthProvider['icon']; size?: number }) {
  if ('type' in icon) return <ProviderIcon type={icon.type} size={size} />;
  return icon.src ? (
    <img src={icon.src} width={size} height={size} alt="" className={s.pluginIcon} />
  ) : (
    <ProviderIcon type="plugin" size={size} />
  );
}

/** Modal title: brand glyph, name and a quiet caption. */
export function FlowTitle({ icon, title, caption }: { icon: OAuthProvider['icon']; title: string; caption: string }) {
  return (
    <span className={s.title}>
      <span className={s.titleGlyph}>
        <ProviderGlyph icon={icon} size={18} />
      </span>
      <span className={s.titleText}>
        <span>{title}</span>
        <span className={s.titleCaption}>{caption}</span>
      </span>
    </span>
  );
}

export function CopyButton({ value, label = 'Copy' }: { value: string; label?: string }) {
  const [copied, setCopied] = useState(false);
  useEffect(() => {
    if (!copied) return;
    const timer = window.setTimeout(() => setCopied(false), 1500);
    return () => window.clearTimeout(timer);
  }, [copied]);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(true);
    } catch {
      // No async clipboard outside secure contexts (plain-http LAN access): fall back to a hidden textarea.
      const area = document.createElement('textarea');
      area.value = value;
      area.style.position = 'fixed';
      area.style.opacity = '0';
      document.body.appendChild(area);
      area.select();
      setCopied(document.execCommand('copy'));
      area.remove();
    }
  };
  return (
    <Button size="sm" variant="ghost" icon={copied ? 'check' : 'copy'} onClick={() => void copy()}>
      {copied ? 'Copied' : label}
    </Button>
  );
}

export function Steps({ children }: { children: ReactNode }) {
  return <ol className={s.steps}>{children}</ol>;
}

export function Step({
  title,
  aside,
  htmlFor,
  children,
}: {
  title: string;
  aside?: ReactNode;
  htmlFor?: string;
  children: ReactNode;
}) {
  return (
    <li className={s.step}>
      <div className={s.stepHead}>
        {htmlFor ? (
          <label className={s.stepTitle} htmlFor={htmlFor}>
            {title}
          </label>
        ) : (
          <span className={s.stepTitle}>{title}</span>
        )}
        {aside}
      </div>
      {children}
    </li>
  );
}

/** Auth URL with the host highlighted, plus Copy and Open. */
export function AuthLink({ url }: { url?: string }) {
  const parts = url ? splitAuthUrl(url) : null;
  return (
    <div className={s.linkBlock}>
      <div className={s.urlField} aria-busy={!url}>
        {parts ? (
          <span className={s.urlText} title={url}>
            <span className={s.urlHost}>{parts.host}</span>
            <span className={s.urlRest}>{parts.rest}</span>
          </span>
        ) : (
          <span className={s.skeleton} aria-label="Generating sign-in link" />
        )}
        {url && <CopyButton value={url} />}
      </div>
      <div>
        <Button
          variant="primary"
          icon="external"
          disabled={!isWebUrl(url)}
          onClick={() => isWebUrl(url) && window.open(url, '_blank', 'noopener,noreferrer')}
        >
          Open sign-in page
        </Button>
      </div>
    </div>
  );
}

export function CallbackForm({
  id,
  value,
  placeholder,
  disabled,
  submitting,
  feedback,
  onChange,
  onSubmit,
}: {
  id: string;
  value: string;
  placeholder: string;
  disabled: boolean;
  submitting: boolean;
  feedback?: { tone: 'success' | 'error'; message: string };
  onChange: (value: string) => void;
  onSubmit: () => void;
}) {
  return (
    <>
      <form
        className={s.callbackRow}
        onSubmit={(event) => {
          event.preventDefault();
          onSubmit();
        }}
      >
        <input
          id={id}
          className={s.input}
          value={value}
          onChange={(event) => onChange(event.target.value)}
          placeholder={placeholder}
          disabled={disabled}
          autoComplete="off"
          spellCheck={false}
          aria-invalid={feedback?.tone === 'error'}
        />
        <Button type="submit" disabled={disabled || submitting || !value.trim()}>
          {submitting && <Spinner size={12} />}
          Submit
        </Button>
      </form>
      {feedback && (
        <p className={feedback.tone === 'error' ? s.feedbackError : s.feedbackOk} role={feedback.tone === 'error' ? 'alert' : 'status'}>
          {feedback.message}
        </p>
      )}
    </>
  );
}

/** Footer row: live status on the left, the escape hatch on the right. */
export function StatusBar({
  tone,
  generating,
  label,
  children,
}: {
  tone: 'waiting' | 'error';
  generating?: boolean;
  label: string;
  children?: ReactNode;
}) {
  return (
    <div className={s.statusBar}>
      <p className={cx(s.status, tone === 'error' && s.statusError)} role="status" aria-live="polite">
        {generating ? <Spinner size={12} /> : <span className={s.statusDot} />}
        <span className={s.statusLabel}>{label}</span>
      </p>
      <div className={s.statusActions}>{children}</div>
    </div>
  );
}

export function SuccessView({ title, hint, children }: { title: string; hint?: ReactNode; children: ReactNode }) {
  return (
    <div className={s.success} role="status">
      <span className={s.successMark}>
        <Icon name="check" size={20} strokeWidth={2.25} />
      </span>
      <div className={s.successTitle}>{title}</div>
      {hint && <div className={s.successHint}>{hint}</div>}
      <div className={s.successActions}>{children}</div>
    </div>
  );
}

export function Alert({ children }: { children: ReactNode }) {
  return (
    <div className={s.alert} role="alert">
      <Icon name="alert" size={15} />
      <span>{children}</span>
    </div>
  );
}

export function Note({ children }: { children: ReactNode }) {
  return <p className={s.note}>{children}</p>;
}

/** The sign-in link comes from the server; only open real web pages, never `javascript:` and the like. */
function isWebUrl(url: string | undefined): url is string {
  return /^https?:\/\//i.test(url ?? '');
}

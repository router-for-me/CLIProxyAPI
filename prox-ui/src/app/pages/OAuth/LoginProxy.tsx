import { useId, useState } from 'react';
import { Button, Input } from '~/components/ui';
import { checkLoginProxyUrl, shouldShowLoginProxyError } from './loginProxy';
import s from './OAuthPage.module.css';

/** Optional proxy for logins started from this page. Memory only; never stored. */
export function LoginProxyPanel({
  value,
  rejectedValue,
  onChange,
}: {
  value: string;
  rejectedValue: string | null;
  onChange: (value: string) => void;
}) {
  const inputId = useId();
  const [touched, setTouched] = useState(false);
  const showError = shouldShowLoginProxyError(value, { touched, rejectedValue });
  const valid = checkLoginProxyUrl(value).kind === 'valid';
  return (
    <div className={s.proxyPanel}>
      <div className={s.proxyText}>
        <label htmlFor={inputId} className={s.proxyTitle}>
          Login proxy
        </label>
        <span className={s.proxyHint}>
          Used for new sign-ins from this page and saved with the credential they create. Not stored in the browser.
        </span>
      </div>
      <div className={s.proxyField}>
        <Input
          id={inputId}
          value={value}
          inputMode="url"
          placeholder="socks5://user:pass@host:port"
          autoComplete="off"
          autoCapitalize="off"
          spellCheck={false}
          aria-invalid={showError}
          className={showError ? s.inputError : undefined}
          onChange={(event) => onChange(event.target.value)}
          onBlur={() => setTouched(true)}
        />
        {value && (
          <Button
            variant="ghost"
            onClick={() => {
              onChange('');
              setTouched(false);
            }}
          >
            Clear
          </Button>
        )}
      </div>
      {showError ? (
        <p className={s.proxyError} role="alert">
          Use http, https, socks5 or socks5h with a host (socks5 needs a port), and no path or query.
        </p>
      ) : (
        valid && <p className={s.proxyOk}>New sign-ins will go through this proxy.</p>
      )}
    </div>
  );
}

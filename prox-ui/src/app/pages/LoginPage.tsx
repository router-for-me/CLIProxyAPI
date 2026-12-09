import { useState, type FormEvent } from 'react';
import { useAuthStore } from '@/stores';
import { detectApiBaseFromLocation } from '@/utils/connection';
import { Button, Input } from '~/components/ui';
import { Logo } from '~/layout/Shell';
import { errorMessage } from '~/lib/resource';
import s from './LoginPage.module.css';

export function LoginPage() {
  const login = useAuthStore((st) => st.login);
  const savedBase = useAuthStore((st) => st.apiBase);
  const [apiBase, setApiBase] = useState(savedBase || detectApiBaseFromLocation());
  const [key, setKey] = useState('');
  const [remember, setRemember] = useState(true);
  const [showServer, setShowServer] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await login({ apiBase, managementKey: key, rememberPassword: remember });
    } catch (err) {
      const status = (err as { status?: number }).status;
      setError(status === 401 ? 'That management key was rejected.' : errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className={s.page}>
      <form className={s.card} onSubmit={submit}>
        <div className={s.brand}>
          <Logo size={40} />
          <div>
            <div className={s.name}>prox</div>
            <div className={s.sub}>CLIProxyAPI management</div>
          </div>
        </div>
        <label className={s.field}>
          <span>Management key</span>
          <Input
            type="password"
            autoFocus
            autoComplete="current-password"
            value={key}
            onChange={(e) => setKey(e.target.value)}
            placeholder="Enter your management key"
          />
        </label>
        {showServer ? (
          <label className={s.field}>
            <span>Server</span>
            <Input value={apiBase} onChange={(e) => setApiBase(e.target.value)} />
          </label>
        ) : (
          <button type="button" className={s.link} onClick={() => setShowServer(true)}>
            Connecting to {apiBase} · Change
          </button>
        )}
        <label className={s.remember}>
          <input type="checkbox" checked={remember} onChange={(e) => setRemember(e.target.checked)} />
          Keep me signed in on this browser
        </label>
        {error && <div className={s.error}>{error}</div>}
        <Button type="submit" variant="primary" disabled={busy || !key.trim()} className={s.submit}>
          {busy ? 'Connecting…' : 'Connect'}
        </Button>
      </form>
    </div>
  );
}

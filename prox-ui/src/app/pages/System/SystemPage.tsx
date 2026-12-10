import { useEffect, type ReactNode } from 'react';
import { useAuthStore } from '@/stores';
import { STORAGE_KEY_AUTH } from '@/utils/constants';
import { formatDateTimeValue } from '@/utils/format';
import { ProviderIcon } from '~/components/providers';
import { Badge, Button, IconButton, PageHeader, Spinner } from '~/components/ui';
import { confirm, notify } from '~/components/Toasts';
import { compareVersions, ownerMeta, useLatestVersion, useModels } from './model';
import s from './System.module.css';

const LOGIN_KEYS = [STORAGE_KEY_AUTH, 'isLoggedIn', 'apiBase', 'apiUrl', 'managementKey'];

export function SystemPage() {
  const serverVersion = useAuthStore((st) => st.serverVersion);
  const buildDate = useAuthStore((st) => st.serverBuildDate);
  const apiBase = useAuthStore((st) => st.apiBase);
  const supportsPlugin = useAuthStore((st) => st.supportsPlugin);
  const latest = useLatestVersion();
  const models = useModels();

  // The model list is cached across visits; refetch so it matches the current server.
  useEffect(() => {
    if (models.data) void models.refresh();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const clearLoginData = () =>
    confirm({
      title: 'Clear login data',
      message: 'Remove the saved server address and management key from this browser and sign out?',
      confirmText: 'Clear and sign out',
      danger: true,
      onConfirm: () => {
        useAuthStore.getState().logout();
        LOGIN_KEYS.forEach((key) => localStorage.removeItem(key));
      },
    });

  const copyBase = async () => {
    try {
      await navigator.clipboard.writeText(apiBase);
      notify('Base URL copied', 'success');
    } catch {
      notify('Copy failed', 'error');
    }
  };

  const modelCount = models.data?.reduce((n, g) => n + g.models.length, 0) ?? 0;
  return (
    <div>
      <PageHeader title="Management Center" meta="CLIProxyAPI server and this panel" />

      <section className={s.card}>
        <dl className={s.facts}>
          <Fact label="Server version">
            <span className={s.mono}>{serverVersion ?? 'Unknown'}</span>
            <UpdateBadge current={serverVersion} latest={latest.data} />
          </Fact>
          <Fact label="Build date">{formatDateTimeValue(buildDate) || 'Unknown'}</Fact>
          <Fact label="Latest release">
            {latest.data ? (
              <span className={s.mono}>{latest.data}</span>
            ) : latest.error ? (
              <span className={s.muted} title={latest.error}>
                Check failed
              </span>
            ) : (
              <Spinner />
            )}
          </Fact>
          <Fact label="Panel version">
            <span className={s.mono}>{__APP_VERSION__}</span>
          </Fact>
          <Fact label="Plugins">{supportsPlugin ? 'Supported' : 'Not supported'}</Fact>
        </dl>
        <div className={s.connection}>
          <span className={s.factLabel}>Connected to</span>
          <span className={s.baseUrl}>{apiBase}</span>
          <IconButton icon="copy" label="Copy base URL" onClick={copyBase} />
        </div>
      </section>

      <section className={s.card}>
        <div className={s.cardHeader}>
          <div className={s.cardTitle}>
            Available models
            {models.data && <span className={s.cardMeta}>{modelCount} models from /v1/models</span>}
          </div>
          <Button size="sm" icon="refresh" onClick={() => void models.refresh()} disabled={models.loading}>
            Refresh
          </Button>
        </div>
        {models.error && <div className={s.errorBar}>Could not load models: {models.error}</div>}
        {models.data === null ? (
          models.loading && (
            <div className={s.placeholder}>
              <Spinner /> Loading models
            </div>
          )
        ) : models.data.length === 0 ? (
          <div className={s.placeholder}>No models are available. Add a credential or provider first.</div>
        ) : (
          <table className={s.table}>
            <tbody>
              {models.data.map((group) => {
                const owner = ownerMeta(group.owner);
                return (
                  <tr key={group.owner}>
                    <th scope="row">
                      <span className={s.owner}>
                        <ProviderIcon type={owner.icon} size={16} />
                        {owner.label}
                        <span className={s.ownerCount}>{group.models.length}</span>
                      </span>
                    </th>
                    <td>
                      <div className={s.chips}>
                        {group.models.map((id) => (
                          <span key={id} className={s.chip}>
                            {id}
                          </span>
                        ))}
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </section>

      <section className={s.card}>
        <div className={s.localRow}>
          <div>
            <div className={s.cardTitle}>Local login data</div>
            <div className={s.localBody}>
              This browser remembers the server address and management key. Clearing it signs you out.
            </div>
          </div>
          <Button variant="danger" icon="logout" onClick={clearLoginData}>
            Clear and sign out
          </Button>
        </div>
      </section>
    </div>
  );
}

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className={s.fact}>
      <dt className={s.factLabel}>{label}</dt>
      <dd className={s.factValue}>{children}</dd>
    </div>
  );
}

function UpdateBadge({ current, latest }: { current: string | null; latest: string | null }) {
  if (!current || !latest) return null;
  const diff = compareVersions(latest, current);
  if (diff === null) return null;
  return diff > 0 ? (
    <Badge tone="warning">{latest} available</Badge>
  ) : (
    <Badge tone="success">Up to date</Badge>
  );
}

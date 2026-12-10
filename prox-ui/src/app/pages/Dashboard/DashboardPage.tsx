import { useMemo, type ReactNode } from 'react';
import { Link } from 'react-router-dom';
import type { QuotaProviderType } from '@/features/quota/providers/types';
import { QUOTA_TAB_ORDER } from '@/features/quota/constants';
import { useAuthStore } from '@/stores';
import type { AuthFileItem } from '@/types';
import { Icon } from '~/components/Icon';
import { ProviderIcon, providerMeta } from '~/components/providers';
import { Badge, Button, Empty, PageHeader, Spinner, cx } from '~/components/ui';
import { buildPool, DAY_MS } from '~/features/quota/model';
import { entryAccounts, useQuota, type QuotaEntry } from '~/features/quota/useQuota';
import { fmtDuration, fmtRelative, fmtWeekdayTime, maskEmail } from '~/lib/format';
import { useNow } from '~/lib/useNow';
import { ActivityChart } from './ActivityChart';
import { attentionList, KIND_LABEL, type AttentionItem, type AttentionKind } from './attention';
import { BUCKET_MINUTES, providerOf, useDashboard, type Traffic } from './useDashboard';
import s from './Dashboard.module.css';

const KIND_TONE: Record<AttentionKind, 'danger' | 'warning' | 'neutral'> = {
  signin: 'danger',
  error: 'danger',
  quota: 'warning',
  cooling: 'neutral',
};

const fileLabel = (file: AuthFileItem) => {
  const note = typeof file.note === 'string' ? file.note.trim() : '';
  return note || maskEmail(file.email || file.name);
};

export function DashboardPage() {
  const now = useNow(30_000);
  const data = useDashboard();
  const files = data.files;
  const attention = useMemo(() => attentionList(files ?? [], now), [files, now]);

  return (
    <div>
      <PageHeader
        title="Dashboard"
        meta={<ConnectionMeta />}
        actions={
          <Button
            variant="primary"
            disabled={data.loading}
            onClick={() => window.dispatchEvent(new Event('prox:refresh'))}
          >
            {data.loading ? <Spinner /> : <Icon name="refresh" size={16} />}
            {data.loading ? 'Refreshing…' : 'Refresh'}
          </Button>
        }
      />

      {data.filesError && <div className={s.error}>Could not load credentials: {data.filesError}</div>}
      {data.usageError && (
        <div className={s.error}>
          Could not load API-key usage: {data.usageError}. Request counts below may be incomplete.
        </div>
      )}

      <StatTiles files={files} attention={attention} traffic={data.traffic} keyCounts={data.keyCounts} modelCount={data.modelCount} />

      <RequestsCard traffic={data.traffic} now={now} loading={files === null && !data.filesError} />

      <div className={s.columns}>
        <AttentionCard items={attention} loading={files === null && !data.filesError} now={now} />
        <QuotaSummary now={now} />
      </div>
    </div>
  );
}

function ConnectionMeta() {
  const status = useAuthStore((st) => st.connectionStatus);
  const version = useAuthStore((st) => st.serverVersion);
  const apiBase = useAuthStore((st) => st.apiBase);
  const host = apiBase.replace(/^https?:\/\//, '').replace(/\/+$/, '');
  const label = status === 'connected' ? 'Connected' : status === 'connecting' ? 'Connecting' : 'Disconnected';
  return (
    <span className={s.meta}>
      <span className={s.statusDot} data-status={status} />
      {label}
      {host && (
        <>
          <span className={s.dotSep}>·</span>
          {host}
        </>
      )}
      {version && (
        <>
          <span className={s.dotSep}>·</span>
          v{version.replace(/^v/, '')}
        </>
      )}
    </span>
  );
}

function StatTiles({
  files,
  attention,
  traffic,
  keyCounts,
  modelCount,
}: {
  files: AuthFileItem[] | null;
  attention: AttentionItem[];
  traffic: Traffic;
  keyCounts: Record<string, number> | null;
  modelCount: number | null;
}) {
  const total = files?.length ?? 0;
  const disabled = files?.filter((f) => f.disabled).length ?? 0;
  // Model-only cooldowns still serve other models.
  const serving = total - disabled - attention.filter((a) => a.models === 0).length;
  const kinds = (['signin', 'error', 'quota', 'cooling'] as const)
    .map((kind) => ({ kind, n: attention.filter((a) => a.kind === kind).length }))
    .filter((k) => k.n > 0);
  const requests = traffic.success + traffic.failed;
  const keys = keyCounts ? Object.values(keyCounts).reduce((a, b) => a + b, 0) : null;
  const providers = new Set([
    ...(files ?? []).filter((f) => !f.disabled).map(providerOf),
    ...Object.entries(keyCounts ?? {}).filter(([, n]) => n > 0).map(([id]) => id),
  ]);
  providers.delete('unknown');

  return (
    <div className={s.tiles}>
      <Tile label="Credentials serving" to="/auth-files">
        {files ? (
          <>
            <span className={s.tileValue}>{serving}</span>
            <span className={s.tileOf}>of {total}</span>
          </>
        ) : (
          <span className={s.tileValue}>—</span>
        )}
        <Sub>{disabled ? `${disabled} disabled` : 'None disabled'}</Sub>
      </Tile>
      <Tile label="Needs attention" to="/auth-files">
        <span className={cx(s.tileValue, attention.length > 0 && s.tileWarn)}>{files ? attention.length : '—'}</span>
        <Sub>{kinds.length ? kinds.map((k) => `${k.n} ${KIND_LABEL[k.kind].toLowerCase()}`).join(' · ') : 'All healthy'}</Sub>
      </Tile>
      <Tile label="Success rate">
        <span className={s.tileValue}>{requests ? `${Math.round((traffic.success / requests) * 1000) / 10}%` : '—'}</span>
        <Sub>
          {traffic.success} ok · <span className={cx(traffic.failed > 0 && s.failText)}>{traffic.failed} failed</span>
        </Sub>
      </Tile>
      <Tile label="Providers" to="/ai-providers">
        <span className={s.tileValue}>{files || keyCounts ? providers.size : '—'}</span>
        <Sub>
          {keys === null ? 'Loading config' : `${keys} API ${keys === 1 ? 'key' : 'keys'}`}
          {modelCount !== null && ` · ${modelCount} models`}
        </Sub>
      </Tile>
    </div>
  );
}

function Tile({ label, to, children }: { label: string; to?: string; children: ReactNode }) {
  const body = (
    <>
      <div className={s.tileLabel}>
        {label}
        {to && <Icon name="chevronRight" size={14} />}
      </div>
      <div className={cx(s.tileRow, 'tnum')}>{children}</div>
    </>
  );
  return to ? (
    <Link to={to} className={cx(s.tile, s.tileLink)}>
      {body}
    </Link>
  ) : (
    <div className={s.tile}>{body}</div>
  );
}

const Sub = ({ children }: { children: ReactNode }) => <span className={s.tileSub}>{children}</span>;

function RequestsCard({ traffic, now, loading }: { traffic: Traffic; now: number; loading: boolean }) {
  const total = traffic.success + traffic.failed;
  const minutes = (traffic.buckets.length || 20) * BUCKET_MINUTES;
  const peak = Math.max(0, ...traffic.buckets.map((b) => b.success + b.failed));
  const busiest = traffic.providers.find((p) => p.success + p.failed > 0);

  return (
    <section className={s.card}>
      <div className={s.cardTop}>
        <div>
          <div className={s.cardTitle}>
            <Icon name="activity" size={18} />
            <span className={s.cardName}>Requests</span>
            <span className={s.cardSub}>last {fmtDuration(minutes * 60_000)}</span>
            {loading && <Spinner size={12} />}
          </div>
          <div className={s.hero}>
            <span className={cx(s.heroValue, 'tnum')}>{total.toLocaleString()}</span>
            <span className={s.heroOf}>{total === 1 ? 'request' : 'requests'}</span>
          </div>
        </div>
        <dl className={s.stats}>
          <Stat label="Succeeded" value={traffic.success.toLocaleString()} />
          <Stat label="Failed" value={traffic.failed.toLocaleString()} />
          <Stat label={`Peak, ${BUCKET_MINUTES} min`} value={peak.toLocaleString()} />
          <Stat
            label="Busiest, all time"
            value={
              busiest ? (
                <>
                  {providerMeta(busiest.id).label}{' '}
                  <span className={s.statMuted}>{(busiest.success + busiest.failed).toLocaleString()}</span>
                </>
              ) : (
                'None'
              )
            }
          />
        </dl>
      </div>

      {traffic.buckets.length ? (
        <ActivityChart buckets={traffic.buckets} now={now} />
      ) : (
        <div className={s.chartEmpty}>{loading ? 'Loading…' : 'No request history reported by the server'}</div>
      )}

      <div className={s.legend}>
        <span className={s.legendTitle}>Per {BUCKET_MINUTES} minutes</span>
        <span className={s.legendItem}>
          <span className={s.swatch} data-tone="success" />
          Succeeded
        </span>
        <span className={s.legendItem}>
          <span className={s.swatch} data-tone="failed" />
          Failed
        </span>
      </div>
    </section>
  );
}

function Stat({ label, value }: { label: string; value: ReactNode }) {
  return (
    <div className={s.stat}>
      <dt>{label}</dt>
      <dd className="tnum">{value}</dd>
    </div>
  );
}

function AttentionCard({ items, loading, now }: { items: AttentionItem[]; loading: boolean; now: number }) {
  return (
    <section className={cx(s.card, s.listCard)}>
      <div className={s.listHeader}>
        <span className={s.cardName}>Needs attention</span>
        {items.length > 0 && <span className={s.cardSub}>{items.length}</span>}
        <Link to="/auth-files" className={s.headerLink}>
          Auth Files <Icon name="chevronRight" size={14} />
        </Link>
      </div>
      {loading ? (
        <div className={s.listEmpty}>
          <Spinner />
        </div>
      ) : items.length === 0 ? (
        <div className={s.listEmpty}>
          <Icon name="check" size={16} />
          Every credential is serving.
        </div>
      ) : (
        <ul className={s.list}>
          {items.map((item) => (
            <li key={item.file.name}>
              <Link to="/auth-files" className={s.row}>
                <ProviderIcon type={String(item.file.type ?? item.file.provider ?? '')} size={18} />
                <div className={s.rowMain}>
                  <div className={s.rowTitle}>
                    <span className={s.rowName}>{fileLabel(item.file)}</span>
                    <Badge tone={KIND_TONE[item.kind]}>{KIND_LABEL[item.kind]}</Badge>
                    {item.models > 0 && (
                      <span className={s.rowHint}>
                        {item.models} {item.models === 1 ? 'model' : 'models'}
                      </span>
                    )}
                  </div>
                  {item.message && (
                    <div className={s.rowMessage} title={item.message}>
                      {item.message}
                    </div>
                  )}
                </div>
                <div className={cx(s.rowRetry, 'tnum')}>
                  {item.retryAt ? (
                    <>
                      <span>Retry {fmtRelative(item.retryAt, now)}</span>
                      <span className={s.rowRetryAt}>{fmtWeekdayTime(item.retryAt)}</span>
                    </>
                  ) : item.kind === 'signin' ? (
                    <span>Sign in from Auth Files</span>
                  ) : null}
                </div>
                <Icon name="chevronRight" size={16} />
              </Link>
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

function QuotaSummary({ now }: { now: number }) {
  const quota = useQuota();
  const groups = useMemo(() => {
    const byType = new Map<QuotaProviderType, QuotaEntry[]>();
    for (const e of quota.entries) byType.set(e.type, [...(byType.get(e.type) ?? []), e]);
    return QUOTA_TAB_ORDER.filter((t) => byType.has(t)).map((type) => {
      const entries = byType.get(type)!;
      const accounts = entries.flatMap((e) => entryAccounts(e, fileLabel(e.file)));
      const pool = buildPool(accounts, quota.history, {
        now,
        from: now - DAY_MS,
        to: now + 7 * DAY_MS,
        burnWindowHours: 3,
        usageFactor: 1,
      });
      const loading = entries.some((e) => e.status === 'loading' || e.status === 'idle');
      const failed = entries.filter((e) => e.status === 'error').length;
      return { type, entries, accounts, pool, loading, failed };
    });
  }, [quota.entries, quota.history, now]);

  return (
    <section className={cx(s.card, s.listCard)}>
      <div className={s.listHeader}>
        <span className={s.cardName}>Quota</span>
        {quota.loading && <Spinner size={12} />}
        <Link to="/quota" className={s.headerLink}>
          Quota Management <Icon name="chevronRight" size={14} />
        </Link>
      </div>
      {quota.credentialsError ? (
        <div className={s.listEmpty}>Could not load credentials.</div>
      ) : groups.length === 0 ? (
        <Empty title="No quota-capable credentials">Claude, Codex, Antigravity and similar accounts report quota here.</Empty>
      ) : (
        <ul className={s.list}>
          {groups.map(({ type, entries, accounts, pool, loading, failed }) => {
            const share = pool.capacity > 0 ? Math.min(100, (pool.current / pool.capacity) * 100) : 0;
            const low = pool.measured > 0 && share < 20;
            return (
              <li key={type}>
                <Link to="/quota" className={s.row}>
                  <ProviderIcon type={type} size={18} />
                  <div className={s.rowMain}>
                    <div className={s.rowTitle}>
                      <span className={s.rowName}>{providerMeta(type).label}</span>
                      <span className={s.rowHint}>
                        {entries.length} {entries.length === 1 ? 'account' : 'accounts'}
                        {failed > 0 && ` · ${failed} failed`}
                      </span>
                      {loading && <Spinner size={11} />}
                    </div>
                    <div className={s.rowMessage}>{poolSummary(pool, loading, now)}</div>
                  </div>
                  <div className={s.quotaValue}>
                    <div className={s.meterTrack}>
                      <div
                        className={cx(s.meterFill, low && s.meterLow)}
                        style={{ width: `${share}%`, background: low ? undefined : providerMeta(type).color }}
                      />
                    </div>
                    <span className="tnum">
                      {pool.measured ? `${Math.round(pool.current)}%` : '—'}
                      <span className={s.quotaOf}> / {Math.round(pool.capacity || accounts.length * 100)}%</span>
                    </span>
                  </div>
                  <Icon name="chevronRight" size={16} />
                </Link>
              </li>
            );
          })}
        </ul>
      )}
    </section>
  );
}

function poolSummary(pool: ReturnType<typeof buildPool>, loading: boolean, now: number): string {
  if (pool.measured === 0) return loading ? 'Checking…' : 'Not reported';
  const reset = pool.nextReset && `+${Math.round(pool.nextReset.delta)}% ${fmtWeekdayTime(pool.nextReset.t)}`;
  if (pool.emptyAt !== null && pool.emptyAt <= now) return reset ? `Empty now · ${reset}` : 'Empty now';
  if (reset) return reset;
  return pool.emptyAt ? `Empty ${fmtWeekdayTime(pool.emptyAt)}` : 'No reset scheduled';
}

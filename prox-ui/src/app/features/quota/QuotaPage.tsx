import { useCallback, useMemo, useState, type ReactNode } from 'react';
import type { QuotaProviderType } from '@/features/quota/providers/types';
import { QUOTA_TAB_ORDER } from '@/features/quota/constants';
import { Icon } from '~/components/Icon';
import { ProviderIcon, providerMeta } from '~/components/providers';
import { Button, Dropdown, Empty, PageHeader, Segmented, Spinner, cx } from '~/components/ui';
import { fmtDuration, fmtMonthDay, fmtRelative, fmtWeekdayTime, maskEmail } from '~/lib/format';
import { useNow } from '~/lib/useNow';
import { DAY_MS, HOUR_MS, buildPool, drainSeries, type Pool } from './model';
import { PoolChart, type ChartSeries } from './PoolChart';
import { entryAccounts, useQuota, type QuotaEntry } from './useQuota';
import s from './QuotaPage.module.css';

type Mode = 'remaining' | 'drain';
type BurnWindow = '1' | '3' | '6';
type FutureUsage = 'same' | 'idle' | 'half' | 'double';

const USAGE_FACTOR: Record<FutureUsage, number> = { same: 1, idle: 0, half: 0.5, double: 2 };
const USAGE_OPTIONS = [
  { value: 'same' as const, label: 'Same as now' },
  { value: 'half' as const, label: 'Half of now' },
  { value: 'double' as const, label: 'Double' },
  { value: 'idle' as const, label: 'No usage' },
];
const SPAN_DAYS = 14;
const PAST_DAYS = 3;
/** Stats look a little past the visible span so "Not by …" means something. */
const STATS_HORIZON_DAYS = 4;
/** Providers hidden from the tab row unless the user has such a credential. */
const OPTIONAL_TABS = new Set<QuotaProviderType>(['copilot', 'plugin']);

const startOfDay = (t: number) => {
  const d = new Date(t);
  d.setHours(0, 0, 0, 0);
  return d.getTime();
};

export function QuotaPage() {
  const quota = useQuota();
  const now = useNow(30_000);
  const [tab, setTab] = useState<QuotaProviderType | 'all'>('all');
  const [mode, setMode] = useState<Mode>('remaining');
  const [burnWindow, setBurnWindow] = useState<BurnWindow>('3');
  const [usage, setUsage] = useState<FutureUsage>('same');
  const [showAccounts, setShowAccounts] = useState(false);
  const [showEmails, setShowEmails] = useState(false);
  const [weekOffset, setWeekOffset] = useState(0);

  const from = startOfDay(now - PAST_DAYS * DAY_MS) + weekOffset * 7 * DAY_MS;
  const to = from + SPAN_DAYS * DAY_MS;

  const counts = useMemo(() => {
    const map = new Map<QuotaProviderType, number>();
    for (const e of quota.entries) map.set(e.type, (map.get(e.type) ?? 0) + 1);
    return map;
  }, [quota.entries]);
  const tabs = QUOTA_TAB_ORDER.filter((t) => !OPTIONAL_TABS.has(t) || (counts.get(t) ?? 0) > 0);
  const loaded = quota.entries.filter((e) => e.status === 'success').length;
  const visibleTypes = (tab === 'all' ? tabs : [tab]).filter((t) => (counts.get(t) ?? 0) > 0);

  const labelOf = useCallback(
    (entry: QuotaEntry) => {
      const note = typeof entry.file.note === 'string' ? entry.file.note.trim() : '';
      if (note) return note;
      const raw = entry.file.email || entry.file.name;
      return showEmails ? raw : maskEmail(raw);
    },
    [showEmails]
  );

  return (
    <div>
      <PageHeader
        title="Quota Management"
        meta={
          <>
            {quota.entries.length} credentials <span className={s.dotSep}>·</span> {loaded} loaded
          </>
        }
        actions={
          <>
            <Button icon={showEmails ? 'eyeOff' : 'eye'} onClick={() => setShowEmails((v) => !v)}>
              {showEmails ? 'Hide emails' : 'Show emails'}
            </Button>
            <Button variant="primary" onClick={quota.refreshAll} disabled={quota.loading}>
              {quota.loading ? <Spinner /> : <Icon name="refresh" size={16} />}
              {quota.loading ? 'Refreshing…' : 'Refresh all credentials'}
            </Button>
          </>
        }
      />

      <div className={s.tabs} role="tablist">
        <button
          type="button"
          role="tab"
          aria-selected={tab === 'all'}
          className={cx(s.tab, tab === 'all' && s.tabActive)}
          onClick={() => setTab('all')}
        >
          <Icon name="command" size={16} />
          All <span className={s.tabCount}>{quota.entries.length}</span>
        </button>
        {tabs.map((type) => (
          <button
            key={type}
            type="button"
            role="tab"
            aria-selected={tab === type}
            className={cx(s.tab, tab === type && s.tabActive)}
            onClick={() => setTab(type)}
          >
            <ProviderIcon type={type} size={18} />
            {providerMeta(type).label} <span className={s.tabCount}>{counts.get(type) ?? 0}</span>
          </button>
        ))}
      </div>

      <div className={s.controls}>
        <Segmented
          value={mode}
          onChange={setMode}
          options={[
            { value: 'remaining', label: 'Remaining' },
            { value: 'drain', label: 'Drain rate' },
          ]}
        />
        <Segmented
          label="Burn rate"
          value={burnWindow}
          onChange={setBurnWindow}
          options={[
            { value: '1', label: '1h' },
            { value: '3', label: '3h' },
            { value: '6', label: '6h' },
          ]}
        />
        <Dropdown label="Future usage" value={usage} onChange={setUsage} options={USAGE_OPTIONS} />
        <button
          type="button"
          aria-pressed={showAccounts}
          className={cx(s.toggle, showAccounts && s.toggleOn)}
          onClick={() => setShowAccounts((v) => !v)}
        >
          Accounts
        </button>
        <div className={s.range}>
          <span className={s.rangeLabel}>
            {fmtMonthDay(from)} to {fmtMonthDay(to - 1)}
          </span>
          <button type="button" className={s.rangeStep} aria-label="Previous week" onClick={() => setWeekOffset((w) => w - 1)}>
            <Icon name="chevronLeft" size={16} />
          </button>
          <button
            type="button"
            className={cx(s.toggle, weekOffset === 0 && s.toggleOn)}
            onClick={() => setWeekOffset(0)}
          >
            Today
          </button>
          <button type="button" className={s.rangeStep} aria-label="Next week" onClick={() => setWeekOffset((w) => w + 1)}>
            <Icon name="chevronRight" size={16} />
          </button>
        </div>
      </div>

      {quota.credentialsError && <div className={s.error}>Could not load credentials: {quota.credentialsError}</div>}

      {visibleTypes.length === 0 ? (
        <div className={s.card}>
          <Empty title={quota.entries.length ? 'No credentials for this provider' : 'No quota-capable credentials'}>
            Add an account from OAuth Login or Auth Files and its quota appears here.
          </Empty>
        </div>
      ) : (
        <div className={s.cards}>
          {visibleTypes.map((type) => (
            <ProviderPool
              key={type}
              type={type}
              entries={quota.entries.filter((e) => e.type === type)}
              history={quota.history}
              labelOf={labelOf}
              now={now}
              from={from}
              to={to}
              mode={mode}
              burnWindowHours={Number(burnWindow)}
              usageFactor={USAGE_FACTOR[usage]}
              showAccounts={showAccounts}
              onRefresh={quota.refreshOne}
            />
          ))}
        </div>
      )}
    </div>
  );
}

interface PoolProps {
  type: QuotaProviderType;
  entries: QuotaEntry[];
  history: ReturnType<typeof useQuota>['history'];
  labelOf: (entry: QuotaEntry) => string;
  now: number;
  from: number;
  to: number;
  mode: Mode;
  burnWindowHours: number;
  usageFactor: number;
  showAccounts: boolean;
  onRefresh: (key: string) => void;
}

const ACCOUNT_SHADES = [1, 0.72, 0.5, 0.85, 0.6, 0.4, 0.92, 0.66];

function ProviderPool(props: PoolProps) {
  const { type, entries, history, labelOf, now, from, to, mode, burnWindowHours, usageFactor, showAccounts } = props;
  const meta = providerMeta(type);
  const accounts = useMemo(
    () => entries.flatMap((entry) => entryAccounts(entry, labelOf(entry))),
    [entries, labelOf]
  );
  const pool: Pool = useMemo(
    () =>
      buildPool(accounts, history, {
        now,
        from,
        to: to + STATS_HORIZON_DAYS * DAY_MS,
        burnWindowHours,
        usageFactor,
      }),
    [accounts, history, now, from, to, burnWindowHours, usageFactor]
  );
  const loading = entries.some((e) => e.status === 'loading' || e.status === 'idle');
  const failed = entries.filter((e) => e.status === 'error');

  const accountColor = (index: number) =>
    `color-mix(in srgb, ${meta.color} ${Math.round(ACCOUNT_SHADES[index % ACCOUNT_SHADES.length] * 100)}%, var(--muted))`;

  let series: ChartSeries[];
  let yMax: number;
  let formatY: (v: number) => string;
  if (mode === 'drain') {
    const bucket = HOUR_MS * Math.max(1, burnWindowHours);
    const list = showAccounts
      ? pool.accounts.map((a, i) => ({
          id: a.account.id,
          label: a.account.label,
          color: accountColor(i),
          faint: true,
          recorded: drainSeries(a.recorded, bucket),
          projected: drainSeries(a.projected, bucket),
        }))
      : [
          {
            id: 'pool',
            color: meta.color,
            recorded: drainSeries(pool.recorded, bucket),
            projected: drainSeries(pool.projected, bucket),
          },
        ];
    const peak = Math.max(1, ...list.flatMap((sr) => [...sr.recorded, ...sr.projected].map((p) => p.v)));
    yMax = Math.ceil(peak / 5) * 5;
    series = list;
    formatY = (v) => `${v.toFixed(v < 10 ? 1 : 0)}%/h`;
  } else if (showAccounts) {
    series = pool.accounts.map((a, i) => ({
      id: a.account.id,
      label: a.account.label,
      color: accountColor(i),
      faint: pool.accounts.length > 1,
      recorded: a.recorded,
      projected: a.projected,
    }));
    yMax = 100;
    formatY = (v) => `${Math.round(v)}%`;
  } else {
    series = [{ id: 'pool', color: meta.color, recorded: pool.recorded, projected: pool.projected }];
    yMax = Math.max(100, pool.capacity);
    formatY = (v) => `${Math.round(v)}%`;
  }

  const poolView = mode === 'remaining' && !showAccounts;
  const horizonEnd = to + STATS_HORIZON_DAYS * DAY_MS;

  return (
    <section className={s.card}>
      <div className={s.cardTop}>
        <div>
          <div className={s.cardTitle}>
            <ProviderIcon type={type} size={20} />
            <span className={s.cardName}>{meta.label}</span>
            <span className={s.cardSub}>
              {entries.length} {entries.length === 1 ? 'account' : 'accounts'}
              {accounts.length > entries.length && ` · ${accounts.length} pools`}
            </span>
            {loading && <Spinner size={12} />}
          </div>
          <div className={s.hero}>
            <span className={cx(s.heroValue, 'tnum')}>{pool.measured ? `${Math.round(pool.current)}%` : '—'}</span>
            <span className={s.heroOf}>of {Math.round(pool.capacity)}%</span>
            {pool.measured < accounts.length && (
              <span className={s.heroNote}>{accounts.length - pool.measured} not reported</span>
            )}
          </div>
        </div>
        <dl className={s.stats}>
          <Stat
            label="Pool empty"
            value={
              pool.emptyAt === null
                ? `Not by ${fmtMonthDay(horizonEnd)}`
                : pool.emptyAt <= now
                  ? 'Empty now'
                  : fmtWeekdayTime(pool.emptyAt)
            }
          />
          <Stat
            label="First empty"
            value={pool.firstEmpty ? `${pool.firstEmpty.label} in ${fmtDuration(pool.firstEmpty.at - now)}` : 'None'}
            title={pool.firstEmpty?.label}
          />
          <Stat
            label="Next reset"
            value={
              pool.nextReset ? (
                <>
                  <strong>+{Math.round(pool.nextReset.delta)}%</strong> {fmtWeekdayTime(pool.nextReset.t)}
                </>
              ) : (
                'None scheduled'
              )
            }
          />
          <Stat label={`Burn, last ${burnWindowHours}h`} value={`${pool.burnPerHour.toFixed(1)}%/h`} />
        </dl>
      </div>

      <PoolChart
        series={series}
        from={from}
        to={to}
        now={now}
        yMax={yMax}
        formatY={formatY}
        jumps={poolView ? pool.jumps : []}
        emptyAt={poolView ? pool.emptyAt : null}
        fill={series.length === 1}
      />

      <div className={s.legend}>
        <span className={s.legendTitle}>{showAccounts ? 'Accounts' : 'Pool'}</span>
        {showAccounts ? (
          series.map((sr) => (
            <span key={sr.id} className={s.legendItem}>
              <span className={s.legendSolid} style={{ background: sr.color }} />
              {sr.label}
            </span>
          ))
        ) : (
          <>
            <span className={s.legendItem}>
              <span className={s.legendSolid} style={{ background: meta.color }} />
              Recorded
            </span>
            <span className={s.legendItem}>
              <span className={s.legendDashed} style={{ color: meta.color }} />
              Projected
            </span>
          </>
        )}
      </div>

      {showAccounts && (
        <AccountTable pool={pool} entries={entries} now={now} onRefresh={props.onRefresh} />
      )}

      {failed.length > 0 && (
        <div className={s.failures}>
          {failed.map((entry) => (
            <div key={entry.key} className={s.failure}>
              <Icon name="alert" size={14} />
              <span className={s.failureName}>{labelOf(entry)}</span>
              <span className={s.failureMsg}>{entry.status === 'error' ? entry.error : ''}</span>
              <button type="button" className={s.linkButton} onClick={() => props.onRefresh(entry.key)}>
                Retry
              </button>
            </div>
          ))}
        </div>
      )}
    </section>
  );
}

function Stat({ label, value, title }: { label: string; value: ReactNode; title?: string }) {
  return (
    <div className={s.stat} title={title}>
      <dt>{label}</dt>
      <dd className="tnum">{value}</dd>
    </div>
  );
}

function AccountTable({
  pool,
  entries,
  now,
  onRefresh,
}: {
  pool: Pool;
  entries: QuotaEntry[];
  now: number;
  onRefresh: (key: string) => void;
}) {
  const entryFor = (id: string) => entries.find((e) => id === e.key || id.startsWith(`["${e.key}"`));
  return (
    <table className={s.table}>
      <thead>
        <tr>
          <th>Account</th>
          <th>Remaining</th>
          <th>Burn</th>
          <th>Empty</th>
          <th>Next reset</th>
          <th>Checked</th>
          <th />
        </tr>
      </thead>
      <tbody>
        {pool.accounts.map((a) => {
          const entry = entryFor(a.account.id);
          const checked = entry?.status === 'success' ? entry.fetchedAt : null;
          const remaining = a.account.remaining ?? 0;
          return (
            <tr key={a.account.id}>
              <td className={s.accountName}>{a.account.label}</td>
              <td>
                <div className={s.meter}>
                  <div className={s.meterTrack}>
                    <div className={s.meterFill} style={{ width: `${remaining}%` }} />
                  </div>
                  <span className="tnum">{Math.round(remaining)}%</span>
                </div>
              </td>
              <td className="tnum">{a.burnPerHour.toFixed(1)}%/h</td>
              <td className="tnum">{a.emptyAt ? `in ${fmtDuration(a.emptyAt - now)}` : '—'}</td>
              <td className="tnum">{a.account.resetAtMs ? fmtRelative(nextReset(a.account, now), now) : '—'}</td>
              <td className="tnum">{checked ? fmtRelative(checked, now) : '—'}</td>
              <td>
                {entry && (
                  <button type="button" className={s.linkButton} onClick={() => onRefresh(entry.key)}>
                    Refresh
                  </button>
                )}
              </td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}

function nextReset(account: { resetAtMs: number | null; periodHours: number | null }, now: number): number {
  let t = account.resetAtMs as number;
  const period = (account.periodHours ?? 0) * HOUR_MS;
  if (period > 0) while (t <= now) t += period;
  return t;
}

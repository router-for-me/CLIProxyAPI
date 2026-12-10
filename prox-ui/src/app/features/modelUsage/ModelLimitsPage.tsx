import { useCallback, useMemo, useState, type FormEvent, type ReactNode } from 'react';
import { useNotificationStore } from '@/stores';
import { Icon } from '~/components/Icon';
import { ProviderIcon, providerMeta } from '~/components/providers';
import { Button, Empty, IconButton, Input, PageHeader, Spinner, cx } from '~/components/ui';
import { fmtDateTime, fmtMonthDay, fmtRelative, fmtWeekdayTime } from '~/lib/format';
import { createResource, errorMessage } from '~/lib/resource';
import { useNow } from '~/lib/useNow';
import { DAY_MS, buildPool, nextResetAfter, resetsIn, type Account, type History } from '../quota/model';
import { entryAccounts, entryLabel, useQuota, type QuotaEntry } from '../quota/useQuota';
import q from '../quota/QuotaPage.module.css';
import { modelGroupsApi } from './api';
import {
  buildModelSuggestions,
  groupPatterns,
  parseModelPatterns,
  selectGroupMembers,
  windowLabel,
  type GroupMember,
  type ModelGroup,
} from './logic';
import { readyModels, useServedModels } from './useServedModels';
import s from './ModelLimitsPage.module.css';

const useModelGroups = createResource(modelGroupsApi.list);

/** Long enough to see the next monthly reset of every account. */
const HORIZON_DAYS = 40;
const PAST_DAYS = 3;
const BURN_WINDOW_HOURS = 3;

/** The provider key "claude" is the Claude Code subscription. */
const providerLabel = (type: string) => (type === 'claude' ? 'Claude Code' : providerMeta(type).label);

export function ModelLimitsPage() {
  const groups = useModelGroups();
  const quota = useQuota();
  const notify = useNotificationStore((st) => st.showNotification);
  const confirm = useNotificationStore((st) => st.showConfirmation);
  const now = useNow(30_000);
  const [name, setName] = useState('');
  const [patterns, setPatterns] = useState('');
  const [saving, setSaving] = useState(false);
  const [showEmails, setShowEmails] = useState(false);

  const fileNames = useMemo(() => quota.entries.map((e) => e.file.name), [quota.entries]);
  const served = useServedModels(fileNames);
  const servedByFile = useMemo(() => readyModels(served), [served]);
  const servedLoading = fileNames.some((n) => !served[n] || served[n].status === 'loading');
  const servedFailed = [...new Set(fileNames)].filter((n) => served[n]?.status === 'error');

  const list = groups.data;
  const suggestions = useMemo(
    () =>
      list
        ? buildModelSuggestions(
            quota.entries.map((e) => ({ provider: providerLabel(e.type), models: servedByFile[e.file.name] ?? [] })),
            list
          )
        : [],
    [list, quota.entries, servedByFile]
  );
  const labelOf = useCallback((entry: QuotaEntry) => entryLabel(entry, showEmails), [showEmails]);
  const loaded = quota.entries.filter((e) => e.status === 'success').length;

  const saveGroup = async (groupName: string, models: string[]) => {
    setSaving(true);
    try {
      await modelGroupsApi.save(groupName, models);
      notify(`Added ${groupName}`, 'success');
      await groups.refresh();
      return true;
    } catch (error) {
      notify(`Could not save ${groupName}: ${errorMessage(error)}`, 'error');
      return false;
    } finally {
      setSaving(false);
    }
  };

  const onSubmit = async (event: FormEvent) => {
    event.preventDefault();
    const groupName = name.trim();
    if (groupName && (await saveGroup(groupName, parseModelPatterns(patterns)))) {
      setName('');
      setPatterns('');
    }
  };

  const onDelete = (groupName: string) =>
    confirm({
      title: 'Remove model',
      message: `Stop showing limits for ${groupName}?`,
      confirmText: 'Remove',
      variant: 'danger',
      onConfirm: async () => {
        try {
          await modelGroupsApi.remove(groupName);
          await groups.refresh();
        } catch (error) {
          notify(`Could not remove ${groupName}: ${errorMessage(error)}`, 'error');
        }
      },
    });

  return (
    <div>
      <PageHeader
        title="Model Limits"
        meta={
          <>
            {list ? `${list.length} ${list.length === 1 ? 'model' : 'models'}` : '…'} <span className={q.dotSep}>·</span> {loaded} of{' '}
            {quota.entries.length} accounts loaded
          </>
        }
        actions={
          <>
            <Button icon={showEmails ? 'eyeOff' : 'eye'} onClick={() => setShowEmails((v) => !v)}>
              {showEmails ? 'Hide emails' : 'Show emails'}
            </Button>
            <Button variant="primary" onClick={quota.refreshAll} disabled={quota.loading}>
              {quota.loading ? <Spinner /> : <Icon name="refresh" size={16} />}
              {quota.loading ? 'Refreshing…' : 'Refresh limits'}
            </Button>
          </>
        }
      />
      <p className={s.subtitle}>
        Subscription limits of every account that can serve a model, merged into one pool. For example Claude Opus 5.5
        through Kiro, Claude Code and Devin.
      </p>

      {groups.error && (
        <div className={q.error}>
          {list ? 'Could not refresh the model list' : 'Could not load the model list'}: {groups.error}
        </div>
      )}
      {quota.credentialsError && <div className={q.error}>Could not load credentials: {quota.credentialsError}</div>}

      {!list ? (
        !groups.error && (
          <div className={q.card}>
            <Spinner />
          </div>
        )
      ) : (
        <div className={q.cards}>
          <section className={q.card}>
            <form className={s.addForm} onSubmit={(event) => void onSubmit(event)}>
              <label className={s.field}>
                <span>Model name</span>
                <Input
                  value={name}
                  placeholder="e.g. Claude Opus 5.5"
                  disabled={saving}
                  onChange={(event) => setName(event.target.value)}
                />
              </label>
              <label className={cx(s.field, s.fieldWide)}>
                <span>Model ids (optional)</span>
                <Input
                  value={patterns}
                  placeholder="e.g. claude-opus-5-5, claude-opus-5*"
                  disabled={saving}
                  onChange={(event) => setPatterns(event.target.value)}
                />
              </label>
              <Button type="submit" variant="primary" icon="plus" disabled={saving || !name.trim()}>
                Add model
              </Button>
            </form>
            <p className={s.hint}>
              Comma-separated ids; a trailing * matches a prefix. Leave empty to match by name: Claude Opus 5.5 matches
              claude-opus-5-5.
            </p>
            {suggestions.length > 0 && (
              <div className={s.chips}>
                <span className={s.chipsLabel}>Quick add</span>
                {suggestions.map((suggestion) => (
                  <button
                    key={suggestion.name}
                    type="button"
                    className={s.chip}
                    disabled={saving}
                    title={`Served by ${suggestion.providers.join(', ')}`}
                    onClick={() => void saveGroup(suggestion.name, [])}
                  >
                    <Icon name="plus" size={12} />
                    {suggestion.name}
                  </button>
                ))}
              </div>
            )}
            {servedFailed.length > 0 && (
              <p className={s.hint}>
                Could not read the served models of {servedFailed.length}{' '}
                {servedFailed.length === 1 ? 'credential' : 'credentials'}; they are left out.
              </p>
            )}
          </section>

          {list.length === 0 ? (
            <div className={q.card}>
              <Empty title="No models added">Add a model to see the limits of every account that serves it.</Empty>
            </div>
          ) : (
            list.map((group) => (
              <GroupCard
                key={group.name}
                group={group}
                members={selectGroupMembers(quota.entries, servedByFile, group)}
                history={quota.history}
                labelOf={labelOf}
                now={now}
                matching={servedLoading}
                onDelete={() => onDelete(group.name)}
                onRefresh={quota.refreshOne}
              />
            ))
          )}
        </div>
      )}
    </div>
  );
}

interface GroupCardProps {
  group: ModelGroup;
  members: GroupMember[];
  history: History;
  labelOf: (entry: QuotaEntry) => string;
  now: number;
  /** Served model lists are still loading, so membership may grow. */
  matching: boolean;
  onDelete: () => void;
  onRefresh: (key: string) => void;
}

function GroupCard({ group, members, history, labelOf, now, matching, onDelete, onRefresh }: GroupCardProps) {
  const accounts: Account[] = members.flatMap(({ entry, lanes }) =>
    entryAccounts(entry.status === 'success' ? { ...entry, lanes } : entry, labelOf(entry))
  );
  const horizon = now + HORIZON_DAYS * DAY_MS;
  const pool = buildPool(accounts, history, {
    now,
    from: now - PAST_DAYS * DAY_MS,
    to: horizon,
    burnWindowHours: BURN_WINDOW_HOURS,
    usageFactor: 1,
  });
  const earliestReset = Math.min(...accounts.flatMap((a) => resetsIn(a, now, horizon).slice(0, 1)));
  const providers = [...new Set(members.map((m) => m.entry.type))];
  const loading = matching || members.some((m) => m.entry.status === 'loading' || m.entry.status === 'idle');

  return (
    <section className={q.card}>
      <div className={q.cardTop}>
        <div>
          <div className={q.cardTitle}>
            <span className={q.cardName}>{group.name}</span>
            <span className={s.patterns}>
              {groupPatterns(group).map((pattern) => (
                <code key={pattern}>{pattern}</code>
              ))}
            </span>
            {loading && <Spinner size={12} />}
          </div>
          <div className={q.hero}>
            <span className={cx(q.heroValue, 'tnum')}>{pool.measured ? (pool.current / 100).toFixed(1) : '—'}</span>
            <span className={q.heroOf}>
              of {accounts.length} {accounts.length === 1 ? 'account' : 'accounts'} left
            </span>
            {pool.measured < accounts.length && (
              <span className={q.heroNote}>{accounts.length - pool.measured} not reported</span>
            )}
          </div>
          {providers.length > 0 && (
            <div className={s.providers}>
              {providers.map((type) => (
                <span key={type} className={s.providerTag}>
                  <ProviderIcon type={type} size={14} />
                  {providerLabel(type)}
                </span>
              ))}
            </div>
          )}
        </div>
        <div className={s.side}>
          <IconButton icon="trash" label={`Remove ${group.name}`} onClick={onDelete} />
          <dl className={q.stats}>
            <Stat
              label="Next reset"
              value={
                pool.nextReset ? (
                  <>
                    <strong>+{(pool.nextReset.delta / 100).toFixed(1)}</strong> {fmtWeekdayTime(pool.nextReset.t)}
                  </>
                ) : Number.isFinite(earliestReset) ? (
                  fmtDateTime(earliestReset)
                ) : (
                  'None scheduled'
                )
              }
            />
            <Stat
              label="Projected empty"
              value={
                pool.measured === 0 || pool.burnPerHour <= 0
                  ? 'No burn data yet'
                  : pool.emptyAt === null
                    ? `Not by ${fmtMonthDay(horizon)}`
                    : pool.emptyAt <= now
                      ? 'Empty now'
                      : fmtDateTime(pool.emptyAt)
              }
            />
            <Stat label={`Burn, last ${BURN_WINDOW_HOURS}h`} value={`${pool.burnPerHour.toFixed(1)}%/h`} />
          </dl>
        </div>
      </div>

      {members.length === 0 ? (
        <p className={s.muted}>
          {matching ? 'Matching accounts…' : 'No account with quota data serves this model.'}
        </p>
      ) : (
        <LaneTable members={members} labelOf={labelOf} now={now} onRefresh={onRefresh} />
      )}
    </section>
  );
}

function Stat({ label, value }: { label: string; value: ReactNode }) {
  return (
    <div className={q.stat}>
      <dt>{label}</dt>
      <dd className="tnum">{value}</dd>
    </div>
  );
}

function LaneTable({
  members,
  labelOf,
  now,
  onRefresh,
}: {
  members: GroupMember[];
  labelOf: (entry: QuotaEntry) => string;
  now: number;
  onRefresh: (key: string) => void;
}) {
  return (
    <table className={cx(q.table, s.table)}>
      <colgroup>
        <col className={s.colProvider} />
        <col />
        <col className={s.colWindow} />
        <col className={s.colRemaining} />
        <col className={s.colReset} />
        <col className={s.colAction} />
      </colgroup>
      <thead>
        <tr>
          <th>Provider</th>
          <th>Account</th>
          <th>Window</th>
          <th>Remaining</th>
          <th>Resets</th>
          <th />
        </tr>
      </thead>
      <tbody>
        {members.flatMap(({ entry, lanes }) => {
          const provider = (
            <td className={s.provider}>
              <ProviderIcon type={entry.type} size={16} />
              <span>{providerLabel(entry.type)}</span>
            </td>
          );
          const action = (
            <td className={s.action}>
              <button type="button" className={q.linkButton} onClick={() => onRefresh(entry.key)}>
                {entry.status === 'error' ? 'Retry' : 'Refresh'}
              </button>
            </td>
          );
          if (lanes.length === 0) {
            return [
              <tr key={entry.key}>
                {provider}
                <td className={cx(q.accountName, s.ellipsis)} title={labelOf(entry)}>
                  {labelOf(entry)}
                </td>
                <td>—</td>
                <td colSpan={2} className={s.ellipsis} title={entry.status === 'error' ? entry.error : undefined}>
                  {entry.status === 'error' ? (
                    <span className={s.failure}>
                      <Icon name="alert" size={14} />
                      {entry.error}
                    </span>
                  ) : (
                    <Spinner size={12} />
                  )}
                </td>
                {action}
              </tr>,
            ];
          }
          return lanes.map((lane) => {
            const account = lane.groupName ? `${labelOf(entry)} · ${lane.groupName}` : labelOf(entry);
            const reset = nextResetAfter({ resetAtMs: lane.anchorMs, periodHours: lane.periodHours }, now);
            return (
              <tr key={lane.name}>
                {provider}
                <td className={cx(q.accountName, s.ellipsis)} title={account}>
                  {account}
                </td>
                <td>{windowLabel(lane.periodHours)}</td>
                <td>
                  {lane.remaining === null ? (
                    '—'
                  ) : (
                    <div className={q.meter}>
                      <div className={q.meterTrack}>
                        <div className={q.meterFill} style={{ width: `${lane.remaining}%` }} />
                      </div>
                      <span className="tnum">{Math.round(lane.remaining)}%</span>
                    </div>
                  )}
                </td>
                <td className="tnum" title={reset === null ? undefined : fmtDateTime(reset)}>
                  {reset === null ? '—' : fmtRelative(reset, now)}
                </td>
                {action}
              </tr>
            );
          });
        })}
      </tbody>
    </table>
  );
}

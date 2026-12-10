import { Fragment, useMemo, useRef, useState, type ChangeEvent } from 'react';
import { useNavigate } from 'react-router-dom';
import { authFilesApi } from '@/services/api';
import type { AuthFileItem } from '@/types';
import { MAX_AUTH_FILE_SIZE } from '@/utils/constants';
import { Icon } from '~/components/Icon';
import { PROVIDERS, ProviderIcon, providerMeta } from '~/components/providers';
import { confirm, notify } from '~/components/Toasts';
import { Badge, Button, Empty, PageHeader, SearchInput, Spinner, Switch, cx } from '~/components/ui';
import { priorityTierLabel, resolvePriorityTier } from '~/features/authFiles/priorityTier';
import { useCredentials } from '~/lib/credentials';
import { fmtBytes, fmtDateTime, fmtDuration, fmtRelative } from '~/lib/format';
import { errorMessage } from '~/lib/resource';
import { useNow } from '~/lib/useNow';
import { EditModal } from './EditModal';
import { PencilIcon } from './PencilIcon';
import { RowMenu, type MenuAction } from './RowMenu';
import { Sparkline } from './Sparkline';
import {
  STATUS_LABEL,
  STATUS_TONE,
  accountLabel,
  activeCooldowns,
  authIndexOf,
  canManualRefresh,
  countSourcePaths,
  credentialRetryMs,
  displayFileName,
  downloadBlob,
  fileActionBlocker,
  fileKey,
  isRuntimeOnly,
  lastRefreshMs,
  noteOf,
  providerOf,
  readableStatusMessage,
  searchHaystack,
  statusOf,
} from './model';
import s from './AuthFilesPage.module.css';

const PROVIDER_ORDER = Object.keys(PROVIDERS);
const providerRank = (key: string) => {
  const index = PROVIDER_ORDER.indexOf(key);
  return index === -1 ? PROVIDER_ORDER.length : index;
};

export function AuthFilesPage() {
  const credentials = useCredentials();
  const navigate = useNavigate();
  const now = useNow(15_000);
  const files = useMemo(() => credentials.data ?? [], [credentials.data]);
  const [tab, setTab] = useState<string>('all');
  const [query, setQuery] = useState('');
  const [showEmails, setShowEmails] = useState(false);
  const [expanded, setExpanded] = useState<string | null>(null);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [pending, setPending] = useState<Set<string>>(new Set());
  /** Optimistic enabled state until the reloaded list confirms it. */
  const [overrides, setOverrides] = useState<Record<string, boolean>>({});
  const [editing, setEditing] = useState<AuthFileItem | null>(null);
  const [uploading, setUploading] = useState(false);
  const [busy, setBusy] = useState(false);
  const uploadInput = useRef<HTMLInputElement>(null);

  const counts = useMemo(() => {
    const map = new Map<string, number>();
    for (const f of files) map.set(providerOf(f), (map.get(providerOf(f)) ?? 0) + 1);
    return map;
  }, [files]);
  const tabs = [...counts.keys()].sort((a, b) => providerRank(a) - providerRank(b) || a.localeCompare(b));
  const activeTab = tab === 'all' || counts.has(tab) ? tab : 'all';

  const visible = useMemo(() => {
    const q = query.trim().toLowerCase();
    return files.filter((f) => {
      const provider = providerOf(f);
      if (activeTab !== 'all' && provider !== activeTab) return false;
      return !q || searchHaystack(f, providerMeta(provider).label).includes(q);
    });
  }, [files, activeTab, query]);

  const sharedPaths = useMemo(() => countSourcePaths(files), [files]);
  const blockerOf = (f: AuthFileItem) => fileActionBlocker(f, sharedPaths);
  const isDisabled = (f: AuthFileItem) => overrides[fileKey(f)] ?? f.disabled === true;
  const activeCount = files.filter((f) => statusOf(f, now) === 'active').length;
  const attention = files.filter((f) => ['error', 'signin', 'quota'].includes(statusOf(f, now))).length;
  /** Bulk delete addresses files by name, so only rows that own their file can be selected. */
  const selectable = visible.filter((f) => blockerOf(f) === null);
  /** Only rows the user can see take part in bulk actions. */
  const selectedFiles = selectable.filter((f) => selected.has(fileKey(f)));
  const allSelected = selectable.length > 0 && selectable.every((f) => selected.has(fileKey(f)));

  const setPendingKey = (key: string, on: boolean) =>
    setPending((prev) => {
      const next = new Set(prev);
      if (on) next.add(key);
      else next.delete(key);
      return next;
    });

  /**
   * refresh() always runs a fetch that starts after this call, so once it settles the list
   * reflects our write. Only the overrides of the write that just finished are dropped:
   * another row's toggle may still be in flight.
   */
  const reload = async (keys: string[] = []) => {
    await credentials.refresh();
    if (keys.length === 0) return;
    setOverrides((prev) => {
      const next = { ...prev };
      for (const key of keys) delete next[key];
      return next;
    });
  };

  const toggleSelected = (key: string) =>
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });

  const setEnabled = async (file: AuthFileItem, enabled: boolean) => {
    const key = fileKey(file);
    setPendingKey(key, true);
    setOverrides((prev) => ({ ...prev, [key]: !enabled }));
    try {
      await authFilesApi.setStatus(file.name, !enabled, authIndexOf(file));
      await reload([key]);
    } catch (error) {
      setOverrides((prev) => {
        const next = { ...prev };
        delete next[key];
        return next;
      });
      notify(`Could not update ${file.name}: ${errorMessage(error)}`, 'error');
    } finally {
      setPendingKey(key, false);
    }
  };

  const refreshToken = async (file: AuthFileItem) => {
    const key = fileKey(file);
    setPendingKey(key, true);
    try {
      await authFilesApi.requestManualRefresh(file.name, authIndexOf(file));
      notify('Token refresh requested', 'info');
      await reload();
    } catch (error) {
      notify(`Refresh failed: ${errorMessage(error)}`, 'error');
    } finally {
      setPendingKey(key, false);
    }
  };

  const resetCooldown = async (file: AuthFileItem) => {
    const index = authIndexOf(file);
    if (!index) return;
    try {
      await authFilesApi.resetCooldown(index);
      notify('Cooldown cleared', 'success');
      await reload();
    } catch (error) {
      notify(`Could not clear cooldown: ${errorMessage(error)}`, 'error');
    }
  };

  const download = async (file: AuthFileItem) => {
    try {
      downloadBlob(file.name, await authFilesApi.download(file.name));
    } catch (error) {
      notify(`Download failed: ${errorMessage(error)}`, 'error');
    }
  };

  const remove = (targets: AuthFileItem[]) => {
    const names = [...new Set(targets.map((f) => f.name))];
    if (names.length === 0) return;
    const one = names.length === 1;
    confirm({
      title: one ? 'Delete credential?' : `Delete ${names.length} credentials?`,
      message: one
        ? `${displayFileName(targets[0], showEmails)} is removed from the server. This cannot be undone.`
        : 'The selected credential files are removed from the server. This cannot be undone.',
      confirmText: 'Delete',
      danger: true,
      onConfirm: async () => {
        try {
          const result = await authFilesApi.deleteFiles(names);
          if (result.failed.length) {
            notify(`Deleted ${result.deleted}, ${result.failed.length} failed: ${result.failed[0].error}`, 'warning');
          } else {
            notify(one ? 'Credential deleted' : `Deleted ${result.deleted} credentials`, 'success');
          }
          setSelected(new Set());
        } catch (error) {
          notify(`Delete failed: ${errorMessage(error)}`, 'error');
        }
        await reload();
      },
    });
  };

  const bulkSetEnabled = async (enabled: boolean) => {
    const targets = selectedFiles.filter((f) => isDisabled(f) === enabled);
    if (targets.length === 0) return;
    setBusy(true);
    const results = await Promise.allSettled(
      targets.map((f) => authFilesApi.setStatus(f.name, !enabled, authIndexOf(f)))
    );
    const failed = results.filter((r) => r.status === 'rejected').length;
    const verb = enabled ? 'Enabled' : 'Disabled';
    notify(
      failed ? `${verb} ${targets.length - failed}, ${failed} failed` : `${verb} ${targets.length}`,
      failed ? 'warning' : 'success'
    );
    setSelected(new Set());
    await reload();
    setBusy(false);
  };

  const upload = async (event: ChangeEvent<HTMLInputElement>) => {
    const picked = Array.from(event.target.files ?? []);
    event.target.value = '';
    const valid = picked.filter((f) => f.name.toLowerCase().endsWith('.json') && f.size <= MAX_AUTH_FILE_SIZE);
    if (valid.length < picked.length) {
      notify(`Skipped ${picked.length - valid.length}: only JSON files up to ${fmtBytes(MAX_AUTH_FILE_SIZE)}`, 'warning');
    }
    if (valid.length === 0) return;
    setUploading(true);
    try {
      const result = await authFilesApi.uploadFiles(valid);
      if (result.failed.length) {
        notify(`Uploaded ${result.uploaded}, ${result.failed.length} failed: ${result.failed[0].error}`, 'warning');
      } else {
        notify(result.uploaded === 1 ? 'Credential uploaded' : `Uploaded ${result.uploaded} credentials`, 'success');
      }
    } catch (error) {
      notify(`Upload failed: ${errorMessage(error)}`, 'error');
    } finally {
      setUploading(false);
    }
    await reload();
  };

  const menuFor = (file: AuthFileItem): MenuAction[] => {
    const key = fileKey(file);
    const actions: MenuAction[] = [];
    if (canManualRefresh(file)) {
      actions.push({ label: 'Refresh token', icon: <Icon name="refresh" size={15} />, disabled: pending.has(key), onSelect: () => refreshToken(file) });
    }
    if (statusOf(file, now) === 'signin') {
      actions.push({ label: 'Sign in again', icon: <Icon name="user" size={15} />, onSelect: () => navigate('/oauth') });
    }
    if (authIndexOf(file) && activeCooldowns(file, now).length) {
      actions.push({ label: 'Clear cooldown', icon: <Icon name="play" size={15} />, onSelect: () => resetCooldown(file) });
    }
    if (blockerOf(file) === null) {
      actions.push(
        { label: 'Download', icon: <Icon name="download" size={15} />, onSelect: () => download(file) },
        { label: 'Edit note & routing', icon: <PencilIcon size={15} />, onSelect: () => setEditing(file) },
        { label: 'Delete', icon: <Icon name="trash" size={15} />, danger: true, onSelect: () => remove([file]) }
      );
    }
    return actions;
  };

  const loadingFirst = credentials.data === null && !credentials.error;

  return (
    <div>
      <PageHeader
        title="Auth Files"
        meta={
          credentials.data && (
            <>
              {files.length} credentials <span className={s.dotSep}>·</span> {activeCount} active{' '}
              {attention > 0 && (
                <>
                  <span className={s.dotSep}>·</span> {attention} need attention
                </>
              )}
            </>
          )
        }
        actions={
          <>
            <Button icon={showEmails ? 'eyeOff' : 'eye'} onClick={() => setShowEmails((v) => !v)}>
              {showEmails ? 'Hide emails' : 'Show emails'}
            </Button>
            <Button variant="primary" disabled={uploading} onClick={() => uploadInput.current?.click()}>
              {uploading ? <Spinner /> : <Icon name="upload" size={16} />}
              {uploading ? 'Uploading…' : 'Upload'}
            </Button>
            <input
              ref={uploadInput}
              type="file"
              accept=".json,application/json"
              multiple
              hidden
              onChange={upload}
            />
          </>
        }
      />

      <div className={s.tabs} role="tablist">
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'all'}
          className={cx(s.tab, activeTab === 'all' && s.tabActive)}
          onClick={() => setTab('all')}
        >
          <Icon name="command" size={16} />
          All <span className={s.tabCount}>{files.length}</span>
        </button>
        {tabs.map((type) => (
          <button
            key={type}
            type="button"
            role="tab"
            aria-selected={activeTab === type}
            className={cx(s.tab, activeTab === type && s.tabActive)}
            onClick={() => setTab(type)}
          >
            <ProviderIcon type={type} size={18} />
            {providerMeta(type).label} <span className={s.tabCount}>{counts.get(type)}</span>
          </button>
        ))}
      </div>

      <div className={s.controls}>
        <SearchInput value={query} onChange={setQuery} placeholder="Search accounts, files, notes" />
        {selectedFiles.length > 0 && (
          <div className={s.bulk}>
            <span className={s.bulkCount}>{selectedFiles.length} selected</span>
            <Button size="sm" variant="ghost" disabled={busy} onClick={() => bulkSetEnabled(true)}>
              Enable
            </Button>
            <Button size="sm" variant="ghost" disabled={busy} onClick={() => bulkSetEnabled(false)}>
              Disable
            </Button>
            <Button size="sm" variant="danger" icon="trash" disabled={busy} onClick={() => remove(selectedFiles)}>
              Delete
            </Button>
            <Button size="sm" variant="ghost" onClick={() => setSelected(new Set())}>
              Clear
            </Button>
          </div>
        )}
      </div>

      {credentials.error && <div className={s.error}>Could not load credentials: {credentials.error}</div>}

      <div className={s.card}>
        {loadingFirst ? (
          <div className={s.loading}>
            <Spinner size={16} />
          </div>
        ) : visible.length === 0 ? (
          <Empty title={files.length ? 'No matching credentials' : 'No auth files yet'}>
            {files.length
              ? 'Try another provider or search.'
              : 'Upload a JSON credential file or sign in from OAuth Login.'}
          </Empty>
        ) : (
          <div className={s.scroll}>
            <table className={s.table}>
              <thead>
                <tr>
                  <th className={s.colCheck}>
                    <Checkbox
                      checked={allSelected}
                      label="Select all"
                      disabled={selectable.length === 0}
                      onChange={() =>
                        setSelected(allSelected ? new Set() : new Set(selectable.map(fileKey)))
                      }
                    />
                  </th>
                  <th>Account</th>
                  <th>Status</th>
                  <th className={s.hideNarrow}>Recent requests</th>
                  <th className={cx(s.num, s.hidePhone)}>Success / Failed</th>
                  <th className={s.hideNarrow}>Last refresh</th>
                  <th className={s.colSwitch}>Enabled</th>
                  <th className={s.colMore} aria-label="Actions" />
                </tr>
              </thead>
              <tbody>
                {visible.map((file) => {
                  const key = fileKey(file);
                  const provider = providerOf(file);
                  const disabled = isDisabled(file);
                  const status = disabled ? 'disabled' : statusOf(file, now);
                  const message = readableStatusMessage(file);
                  const retry = credentialRetryMs(file, now);
                  const refreshed = lastRefreshMs(file);
                  const note = noteOf(file);
                  const isOpen = expanded === key;
                  const runtime = isRuntimeOnly(file);
                  const actions = menuFor(file);
                  const failures = file.failureCount ?? 0;
                  return (
                    <Fragment key={key}>
                      <tr
                        className={cx(s.row, isOpen && s.rowOpen, disabled && s.rowDisabled)}
                        onClick={() => setExpanded(isOpen ? null : key)}
                      >
                        <td className={s.colCheck} onClick={(e) => e.stopPropagation()}>
                          {blockerOf(file) === null && (
                            <Checkbox
                              checked={selected.has(key)}
                              label={`Select ${displayFileName(file, showEmails)}`}
                              onChange={() => toggleSelected(key)}
                            />
                          )}
                        </td>
                        <td>
                          <div className={s.account}>
                            <ProviderIcon type={provider} size={18} />
                            <div className={s.accountText}>
                              <div className={s.accountName}>{note || accountLabel(file, showEmails)}</div>
                              <div className={s.accountSub}>
                                {note ? accountLabel(file, showEmails) : providerMeta(provider).label}
                                {runtime && <span className={s.tag}>virtual</span>}
                              </div>
                            </div>
                          </div>
                        </td>
                        <td>
                          <div className={s.status} title={message || undefined}>
                            <Badge tone={STATUS_TONE[status]}>{STATUS_LABEL[status]}</Badge>
                            {retry !== null && (status === 'quota' || status === 'cooling') && (
                              <span className={s.statusHint}>resets in {fmtDuration(retry)}</span>
                            )}
                            {message && <Icon name="alert" size={14} className={s.statusIcon} />}
                          </div>
                        </td>
                        <td className={s.hideNarrow}>
                          <Sparkline buckets={file.recentRequests ?? []} />
                        </td>
                        <td className={cx(s.num, s.hidePhone)}>
                          <span className={s.ok}>{file.successCount ?? 0}</span>
                          <span className={s.slash}>/</span>
                          <span className={failures > 0 ? s.bad : s.zero}>{failures}</span>
                        </td>
                        <td className={cx(s.hideNarrow, s.muted)} title={refreshed ? fmtDateTime(refreshed) : undefined}>
                          {refreshed ? fmtRelative(refreshed, now) : '—'}
                        </td>
                        <td className={s.colSwitch} onClick={(e) => e.stopPropagation()}>
                          {!runtime && (
                            <Switch
                              checked={!disabled}
                              disabled={pending.has(key)}
                              label={`${disabled ? 'Enable' : 'Disable'} ${displayFileName(file, showEmails)}`}
                              onChange={(on) => setEnabled(file, on)}
                            />
                          )}
                        </td>
                        <td className={s.colMore} onClick={(e) => e.stopPropagation()}>
                          {actions.length > 0 && <RowMenu actions={actions} label={`Actions for ${displayFileName(file, showEmails)}`} />}
                        </td>
                      </tr>
                      {isOpen && (
                        <tr className={s.detailRow}>
                          <td />
                          <td colSpan={7}>
                            <Details
                              file={file}
                              showEmails={showEmails}
                              now={now}
                              message={message}
                              blocker={blockerOf(file)}
                            />
                          </td>
                        </tr>
                      )}
                    </Fragment>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

      {editing && (
        <EditModal
          file={editing}
          title={displayFileName(editing, showEmails)}
          onClose={() => setEditing(null)}
          onSaved={reload}
        />
      )}
    </div>
  );
}

function Details({
  file,
  showEmails,
  now,
  message,
  blocker,
}: {
  file: AuthFileItem;
  showEmails: boolean;
  now: number;
  message: string;
  blocker: string | null;
}) {
  const cooldowns = activeCooldowns(file, now);
  const fields: [string, string][] = [
    ['File', displayFileName(file, showEmails)],
    ['Auth index', authIndexOf(file) ?? '—'],
    ['Priority', priorityTierLabel(resolvePriorityTier(Number.isSafeInteger(file.priority) ? file.priority : undefined))],
    ['Weight', Number.isSafeInteger(file.weight) ? String(file.weight) : 'Default'],
    ['Updated', file.modified ? fmtDateTime(file.modified) : '—'],
  ];
  return (
    <div className={s.details}>
      <dl className={s.fields}>
        {fields.map(([label, value]) => (
          <div key={label}>
            <dt>{label}</dt>
            <dd>{value}</dd>
          </div>
        ))}
      </dl>
      {message && (
        <div className={s.detailBlock}>
          <div className={s.detailLabel}>Status message</div>
          <div className={s.message}>{message}</div>
        </div>
      )}
      {blocker && (
        <div className={s.detailBlock}>
          <div className={s.detailLabel}>File actions</div>
          <div className={s.muted}>Download, edit and delete are unavailable. {blocker}</div>
        </div>
      )}
      {cooldowns.length > 0 && (
        <div className={s.detailBlock}>
          <div className={s.detailLabel}>Cooldowns</div>
          <ul className={s.cooldowns}>
            {cooldowns.map((c, i) => (
              <li key={i}>
                <span>{c.scope === 'credential' ? 'Whole credential' : c.model || 'Model'}</span>
                <span className={s.muted}>{c.reason.replace(/_/g, ' ')}</span>
                <span className={s.cooldownTime}>{fmtDuration(c.remainingMs)}</span>
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  );
}

function Checkbox({
  checked,
  onChange,
  label,
  disabled,
}: {
  checked: boolean;
  onChange: () => void;
  label: string;
  disabled?: boolean;
}) {
  return (
    <button
      type="button"
      role="checkbox"
      aria-checked={checked}
      aria-label={label}
      disabled={disabled}
      className={cx(s.checkbox, checked && s.checkboxOn)}
      onClick={onChange}
    >
      {checked && <Icon name="check" size={12} strokeWidth={3} />}
    </button>
  );
}

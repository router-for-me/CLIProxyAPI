import { useMemo, useState } from 'react';
import { Link } from 'react-router-dom';
import { Icon } from '~/components/Icon';
import { ProviderIcon } from '~/components/providers';
import { confirm, notify } from '~/components/Toasts';
import { Badge, Button, IconButton, PageHeader, Spinner, Switch, cx } from '~/components/ui';
import { errorMessage } from '~/lib/resource';
import {
  FAMILIES,
  buildRows,
  deleteRow,
  displayProxy,
  familyInfo,
  maskKey,
  rowEnabled,
  rowKeys,
  rowName,
  rowProxy,
  setEnabled,
  useProviderConfig,
  type Family,
  type Row,
} from './model';
import { ProviderForm } from './ProviderForm';
import s from './ProvidersPage.module.css';

type Editing = { row?: Row; family: Family } | null;

export function ProvidersPage() {
  const config = useProviderConfig();
  const rows = useMemo(() => buildRows(config.data), [config.data]);
  const [tab, setTab] = useState<Family | 'all'>('all');
  const [showKeys, setShowKeys] = useState(false);
  const [editing, setEditing] = useState<Editing>(null);
  const [busy, setBusy] = useState<string | null>(null);

  const counts = useMemo(() => {
    const map = new Map<Family, number>();
    for (const row of rows) map.set(row.family, (map.get(row.family) ?? 0) + 1);
    return map;
  }, [rows]);
  const visible = tab === 'all' ? rows : rows.filter((r) => r.family === tab);
  const enabledCount = rows.filter(rowEnabled).length;

  const toggle = async (row: Row, enabled: boolean) => {
    setBusy(row.id);
    try {
      await setEnabled(row, enabled);
      await config.refresh();
    } catch (e) {
      notify(errorMessage(e), 'error');
    } finally {
      setBusy(null);
    }
  };

  const remove = (row: Row) =>
    confirm({
      title: 'Delete provider?',
      message: `${rowName(row)} (${familyInfo(row.family).label}) will be removed from the config. Requests routed to it will stop.`,
      confirmText: 'Delete',
      danger: true,
      onConfirm: async () => {
        try {
          await deleteRow(row);
          notify('Provider deleted', 'success');
          await config.refresh();
        } catch (e) {
          notify(errorMessage(e), 'error');
        }
      },
    });

  return (
    <div>
      <PageHeader
        title="AI Providers"
        meta={
          config.data && (
            <>
              {rows.length} {rows.length === 1 ? 'provider' : 'providers'} <span className={s.dotSep}>·</span>{' '}
              {enabledCount} enabled
            </>
          )
        }
        actions={
          <>
            {rows.length > 0 && (
              <Button icon={showKeys ? 'eyeOff' : 'eye'} onClick={() => setShowKeys((v) => !v)}>
                {showKeys ? 'Hide keys' : 'Show keys'}
              </Button>
            )}
            <Button
              variant="primary"
              icon="plus"
              onClick={() => setEditing({ family: tab === 'all' ? 'openai-compatibility' : tab })}
            >
              Add provider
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
          All <span className={s.tabCount}>{rows.length}</span>
        </button>
        {FAMILIES.map((f) => (
          <button
            key={f.id}
            type="button"
            role="tab"
            aria-selected={tab === f.id}
            className={cx(s.tab, tab === f.id && s.tabActive)}
            onClick={() => setTab(f.id)}
          >
            <ProviderIcon type={f.icon} size={18} />
            {f.label} <span className={s.tabCount}>{counts.get(f.id) ?? 0}</span>
          </button>
        ))}
      </div>

      {config.error && <div className={s.error}>Could not load the config: {config.error}</div>}

      <div className={s.card}>
        {!config.data && config.loading ? (
          <div className={s.loading}>
            <Spinner /> Loading providers…
          </div>
        ) : visible.length === 0 ? (
          <EmptyState tab={tab} onAdd={(family) => setEditing({ family })} />
        ) : (
          <table className={s.table}>
            <thead>
              <tr>
                <th>Provider</th>
                <th>API key</th>
                <th>Models</th>
                <th>Proxy</th>
                <th>Enabled</th>
                <th aria-label="Actions" />
              </tr>
            </thead>
            <tbody>
              {visible.map((row) => (
                <ProviderRow
                  key={row.id}
                  row={row}
                  showKeys={showKeys}
                  busy={busy === row.id}
                  onToggle={(enabled) => void toggle(row, enabled)}
                  onEdit={() => setEditing({ row, family: row.family })}
                  onDelete={() => remove(row)}
                />
              ))}
            </tbody>
          </table>
        )}
      </div>

      {editing && (
        <ProviderForm
          row={editing.row}
          initialFamily={editing.family}
          onClose={() => setEditing(null)}
          onSaved={() => {
            setEditing(null);
            void config.refresh();
          }}
        />
      )}
    </div>
  );
}

function ProviderRow({
  row,
  showKeys,
  busy,
  onToggle,
  onEdit,
  onDelete,
}: {
  row: Row;
  showKeys: boolean;
  busy: boolean;
  onToggle: (enabled: boolean) => void;
  onEdit: () => void;
  onDelete: () => void;
}) {
  const info = familyInfo(row.family);
  const keys = rowKeys(row);
  const models = row.config.models ?? [];
  const proxy = rowProxy(row);
  const enabled = rowEnabled(row);
  const prefix = row.config.prefix;

  const copy = async (key: string) => {
    try {
      await navigator.clipboard.writeText(key);
      notify('API key copied', 'success');
    } catch {
      notify('Could not copy to the clipboard', 'error');
    }
  };

  return (
    <tr className={cx(!enabled && s.rowOff)}>
      <td>
        <button type="button" className={s.nameCell} onClick={onEdit}>
          <ProviderIcon type={info.icon} size={18} />
          <span className={s.nameText}>
            <span className={s.name}>
              {rowName(row)}
              {prefix && <Badge>{prefix}/</Badge>}
            </span>
            <span className={s.sub}>{row.config.baseUrl || 'Default endpoint'}</span>
          </span>
        </button>
      </td>
      <td>
        {keys.length ? (
          <span className={s.keyCell}>
            <code className={s.key}>{showKeys ? keys[0] : maskKey(keys[0])}</code>
            <button type="button" className={s.copy} aria-label="Copy API key" title="Copy API key" onClick={() => void copy(keys[0])}>
              <Icon name="copy" size={14} />
            </button>
            {keys.length > 1 && <span className={s.faint}>+{keys.length - 1}</span>}
          </span>
        ) : (
          <span className={s.faint}>No key</span>
        )}
      </td>
      <td className="tnum" title={models.map((m) => (m.alias ? `${m.name} → ${m.alias}` : m.name)).join('\n')}>
        {models.length ? models.length : <span className={s.faint}>—</span>}
      </td>
      <td title={proxy ? displayProxy(proxy) : undefined}>
        {proxy ? <span className={s.truncate}>{displayProxy(proxy)}</span> : <span className={s.faint}>—</span>}
      </td>
      <td>
        <span className={s.switchCell}>
          <Switch label={`Enable ${rowName(row)}`} checked={enabled} disabled={busy} onChange={onToggle} />
          {busy && <Spinner size={12} />}
        </span>
      </td>
      <td className={s.actions}>
        <IconButton icon="pencil" label="Edit" onClick={onEdit} />
        <IconButton icon="trash" label="Delete" onClick={onDelete} />
      </td>
    </tr>
  );
}

const STARTERS: Family[] = ['openai-compatibility', 'claude', 'gemini', 'codex'];

function EmptyState({ tab, onAdd }: { tab: Family | 'all'; onAdd: (family: Family) => void }) {
  if (tab !== 'all') {
    const info = familyInfo(tab);
    return (
      <div className={s.empty}>
        <div className={s.emptyTitle}>No {info.label} providers</div>
        <div className={s.emptyBody}>Add a {info.label} API key and the proxy routes matching requests to it.</div>
        <div className={s.emptyActions}>
          <Button size="sm" onClick={() => onAdd(tab)}>
            <ProviderIcon type={info.icon} size={14} />
            Add {info.label} key
          </Button>
        </div>
      </div>
    );
  }
  return (
    <div className={s.empty}>
      <div className={s.emptyTitle}>No API key providers yet</div>
      <div className={s.emptyBody}>
        Route requests to upstreams you pay for directly: an OpenAI-compatible endpoint such as OpenRouter or a
        local vLLM, or a Claude, Gemini or Codex API key. Accounts you signed in with OAuth work without one.
      </div>
      <div className={s.emptyActions}>
        {STARTERS.map((id) => {
          const info = familyInfo(id);
          return (
            <Button key={id} size="sm" onClick={() => onAdd(id)}>
              <ProviderIcon type={info.icon} size={14} />
              {info.label}
            </Button>
          );
        })}
      </div>
      <Link to="/auth-files" className={s.emptyLink}>
        Manage OAuth accounts in Auth Files
        <Icon name="chevronRight" size={14} />
      </Link>
    </div>
  );
}

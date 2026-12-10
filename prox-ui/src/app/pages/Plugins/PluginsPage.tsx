import { useEffect, useMemo, useState } from 'react';
import { Link } from 'react-router-dom';
import { pluginStoreApi, pluginsApi } from '@/services/api';
import { useAuthStore } from '@/stores';
import type { PluginListEntry, PluginStoreEntry } from '@/types';
import { Icon } from '~/components/Icon';
import { Badge, Button, Empty, IconButton, PageHeader, SearchInput, Spinner, Switch } from '~/components/ui';
import { confirm, notify } from '~/components/Toasts';
import { errorMessage } from '~/lib/resource';
import { ConfigModal } from './ConfigModal';
import {
  STATUS_LABEL,
  pluginStatus,
  pluginTitle,
  repositoryUrl,
  resolveLogo,
  storeTitle,
  useInstalledPlugins,
  usePluginStore,
} from './model';
import s from './Plugins.module.css';

export function PluginsPage({ view }: { view: 'installed' | 'store' }) {
  return view === 'store' ? <StoreView /> : <InstalledView />;
}

/**
 * Both lists are cached across routes, and a change on one page (install, uninstall)
 * changes the other, so a cached list revalidates whenever its page opens.
 */
function useRevalidate(hasData: boolean, refresh: () => Promise<void>) {
  useEffect(() => {
    if (hasData) void refresh();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);
}

function InstalledView() {
  const { data, error, loading, refresh } = useInstalledPlugins();
  useRevalidate(data !== null, refresh);
  const [editing, setEditing] = useState<PluginListEntry | null>(null);
  const [busy, setBusy] = useState<string | null>(null);

  const toggle = async (plugin: PluginListEntry, enabled: boolean) => {
    setBusy(plugin.id);
    try {
      await pluginsApi.updateEnabled(plugin.id, enabled);
      notify(`${pluginTitle(plugin)} ${enabled ? 'enabled' : 'disabled'}`, 'success');
    } catch (err) {
      notify(`Could not update ${pluginTitle(plugin)}: ${errorMessage(err)}`, 'error');
    } finally {
      await refresh();
      setBusy(null);
    }
  };

  const uninstall = (plugin: PluginListEntry) =>
    confirm({
      title: 'Uninstall plugin',
      message: `Delete ${pluginTitle(plugin)} (${plugin.id})? This removes the plugin file and its saved config.`,
      confirmText: 'Uninstall',
      danger: true,
      onConfirm: async () => {
        setBusy(plugin.id);
        try {
          const result = await pluginsApi.deletePlugin(plugin.id);
          notify(`${pluginTitle(plugin)} uninstalled`, 'success');
          if (result.restartRequired) notify('Restart the server to unload it completely', 'warning');
        } catch (err) {
          notify(`Could not uninstall: ${errorMessage(err)}`, 'error');
        } finally {
          await refresh();
          setBusy(null);
        }
      },
    });

  const running = data?.plugins.filter((p) => p.effectiveEnabled).length ?? 0;
  return (
    <div>
      <PageHeader
        title="Plugins"
        meta={
          data &&
          `${data.plugins.length} installed · ${running} running · ${data.pluginsDir.replace(/\/?$/, '/')}`
        }
        actions={
          <Link to="/plugin-store" className={s.primaryLink}>
            <Icon name="store" size={16} />
            Browse store
          </Link>
        }
      />
      {error && <div className={s.errorBar}>{error}</div>}
      {data === null ? (
        loading && <Loading label="Loading plugins" />
      ) : !data.pluginsEnabled && data.plugins.length === 0 ? (
        <PluginsOff dir={data.pluginsDir} />
      ) : (
        <>
          {!data.pluginsEnabled && <OffNotice />}
          <section className={s.listCard}>
            {data.plugins.length === 0 ? (
              <Empty title="No plugins installed">
                Install one from the{' '}
                <Link to="/plugin-store" className={s.emptyLink}>
                  Plugin Store
                </Link>
                , or drop it into <code>{data.pluginsDir}</code>.
              </Empty>
            ) : (
              data.plugins.map((plugin) => {
                const status = pluginStatus(plugin, data.pluginsEnabled);
                const meta = plugin.metadata;
                return (
                  <div key={plugin.id} className={s.row}>
                    <PluginLogo src={plugin.logo} name={pluginTitle(plugin)} />
                    <div className={s.rowMain}>
                      <div className={s.rowTitle}>
                        <span className={s.name}>{pluginTitle(plugin)}</span>
                        {meta?.version && (
                          <span className={s.version}>v{meta.version.replace(/^v/, '')}</span>
                        )}
                        <Badge
                          tone={
                            status === 'active' ? 'success' : status === 'notLoaded' ? 'warning' : 'neutral'
                          }
                        >
                          {STATUS_LABEL[status]}
                        </Badge>
                      </div>
                      <div className={s.rowSub}>
                        <span className={s.mono}>{plugin.id}</span>
                        {meta?.author && <span>{meta.author}</span>}
                        {plugin.path && <span className={s.mono}>{plugin.path}</span>}
                      </div>
                    </div>
                    <div className={s.rowActions}>
                      {busy === plugin.id && <Spinner />}
                      <Switch
                        checked={plugin.enabled}
                        onChange={(v) => void toggle(plugin, v)}
                        label={`Enable ${pluginTitle(plugin)}`}
                        disabled={busy !== null}
                      />
                      <IconButton
                        icon="pencil"
                        label="Configure"
                        onClick={() => setEditing(plugin)}
                        disabled={busy !== null}
                      />
                      <IconButton
                        icon="trash"
                        label="Uninstall"
                        onClick={() => uninstall(plugin)}
                        disabled={busy !== null}
                      />
                    </div>
                  </div>
                );
              })
            )}
          </section>
        </>
      )}
      {editing && (
        <ConfigModal plugin={editing} onClose={() => setEditing(null)} onSaved={() => void refresh()} />
      )}
    </div>
  );
}

function StoreView() {
  const { data, error, loading, refresh } = usePluginStore();
  useRevalidate(data !== null, refresh);
  const [query, setQuery] = useState('');
  const [installing, setInstalling] = useState<string | null>(null);

  const entries = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!data) return [];
    if (!q) return data.plugins;
    return data.plugins.filter((e) =>
      [e.name, e.id, e.author, e.description, ...e.tags].some((v) => v.toLowerCase().includes(q)),
    );
  }, [data, query]);

  const install = (entry: PluginStoreEntry) => {
    const update = entry.installed && entry.updateAvailable;
    confirm({
      title: update ? 'Update plugin' : 'Install plugin',
      message: `Download ${storeTitle(entry)} ${entry.version ? `v${entry.version.replace(/^v/, '')} ` : ''}from ${
        entry.sourceName || 'the registry'
      } and install it into the plugin directory?`,
      confirmText: update ? 'Update' : 'Install',
      onConfirm: async () => {
        setInstalling(entry.storeId);
        try {
          const result = await pluginStoreApi.install(entry.id, {
            sourceId: entry.sourceId,
            // Install the version the confirmation named, not whatever is newest by then.
            ...(entry.version ? { version: entry.version } : {}),
          });
          notify(`${storeTitle(entry)} ${update ? 'updated' : 'installed'}`, 'success');
          if (result.restartRequired) notify('Restart the server to load the new version', 'warning');
          else if (!result.pluginsEnabled) notify('Plugins are off, so it will not run yet', 'warning');
        } catch (err) {
          notify(`Install failed: ${errorMessage(err)}`, 'error');
        } finally {
          await refresh();
          setInstalling(null);
        }
      },
    });
  };

  const installedCount = data?.plugins.filter((e) => e.installed).length ?? 0;
  return (
    <div>
      <PageHeader
        title="Plugin Store"
        meta={data && `${data.plugins.length} plugins · ${installedCount} installed`}
        actions={
          data &&
          data.plugins.length > 0 && (
            <SearchInput value={query} onChange={setQuery} placeholder="Search plugins" />
          )
        }
      />
      {error && <div className={s.errorBar}>{error}</div>}
      {data?.sourceErrors.map((e) => (
        <div key={e.sourceId || e.sourceUrl} className={s.errorBar}>
          {e.sourceName || e.sourceId || e.sourceUrl}: {e.message}
        </div>
      ))}
      {data && !data.pluginsEnabled && <OffNotice store />}
      {data === null ? (
        loading && <Loading label="Loading the plugin registry" />
      ) : (
        <section className={s.listCard}>
          {entries.length === 0 ? (
            <Empty title={query ? 'No matching plugins' : 'The registry is empty'}>
              {query ? `Nothing matches “${query}”.` : 'The plugin registry did not return any plugins.'}
            </Empty>
          ) : (
            entries.map((entry) => (
              <StoreRow
                key={entry.storeId}
                entry={entry}
                installing={installing === entry.storeId}
                disabled={installing !== null}
                onInstall={() => install(entry)}
              />
            ))
          )}
        </section>
      )}
    </div>
  );
}

function StoreRow({
  entry,
  installing,
  disabled,
  onInstall,
}: {
  entry: PluginStoreEntry;
  installing: boolean;
  disabled: boolean;
  onInstall: () => void;
}) {
  const missingAuth = entry.authRequired && !entry.authConfigured;
  const repo = repositoryUrl(entry.homepage || entry.repository);
  return (
    <div className={s.row}>
      <PluginLogo src={entry.logo} name={storeTitle(entry)} />
      <div className={s.rowMain}>
        <div className={s.rowTitle}>
          <span className={s.name}>{storeTitle(entry)}</span>
          {entry.version && <span className={s.version}>v{entry.version.replace(/^v/, '')}</span>}
          {entry.tags.slice(0, 3).map((tag) => (
            <span key={tag} className={s.tag}>
              {tag}
            </span>
          ))}
        </div>
        <div className={s.description} title={entry.description}>
          {entry.description || 'No description'}
        </div>
        <div className={s.rowSub}>
          {entry.author && <span>{entry.author}</span>}
          {entry.license && <span>{entry.license}</span>}
          {entry.sourceName && <span>{entry.sourceName}</span>}
          {repo && (
            <a href={repo} target="_blank" rel="noreferrer" className={s.repoLink}>
              Repository <Icon name="external" size={12} />
            </a>
          )}
        </div>
      </div>
      <div className={s.rowActions}>
        {entry.installed && !entry.updateAvailable ? (
          <Badge tone="success">
            Installed
            {entry.installedVersion && ` v${entry.installedVersion.replace(/^v/, '')}`}
          </Badge>
        ) : (
          <>
            {missingAuth && <span className={s.authHint}>Needs plugins.store-auth</span>}
            <Button
              size="sm"
              icon={installing ? undefined : 'download'}
              onClick={onInstall}
              disabled={disabled || missingAuth}
              title={
                missingAuth ? 'Configure plugins.store-auth before installing from this source' : undefined
              }
            >
              {installing && <Spinner size={12} />}
              {entry.updateAvailable ? `Update to v${entry.version.replace(/^v/, '')}` : 'Install'}
            </Button>
          </>
        )}
      </div>
    </div>
  );
}

function PluginLogo({ src, name }: { src: string; name: string }) {
  const apiBase = useAuthStore((st) => st.apiBase);
  const [failed, setFailed] = useState(false);
  const url = src ? resolveLogo(src, apiBase) : '';
  return (
    <span className={s.logo} aria-hidden="true">
      {url && !failed ? (
        <img src={url} alt="" onError={() => setFailed(true)} />
      ) : (
        name.charAt(0).toUpperCase()
      )}
    </span>
  );
}

function Loading({ label }: { label: string }) {
  return (
    <section className={s.listCard}>
      <div className={s.placeholder}>
        <Spinner /> {label}
      </div>
    </section>
  );
}

function OffNotice({ store }: { store?: boolean }) {
  return (
    <div className={s.notice}>
      <Icon name="alert" size={14} />
      <span>
        Plugins are off (<code>plugins.enabled: false</code>), so{' '}
        {store ? 'installed plugins' : 'these plugins'} will not run until you turn them on in the{' '}
        <Link to="/config">config</Link>.
      </span>
    </div>
  );
}

function PluginsOff({ dir }: { dir: string }) {
  return (
    <section className={s.offCard}>
      <div className={s.offTitle}>Plugins are off</div>
      <p className={s.offBody}>
        This server does not load plugins. Turn them on in the config, then install plugins from the store or
        drop them into <code>{dir}</code>.
      </p>
      <pre className={s.snippet}>{`plugins:\n  enabled: true`}</pre>
      <div className={s.offActions}>
        <Link to="/config" className={s.secondaryLink}>
          Open Config Panel
        </Link>
        <Link to="/plugin-store" className={s.textLink}>
          Browse the store
        </Link>
      </div>
    </section>
  );
}

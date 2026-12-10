import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { configApi } from '@/services/api';
import { useConfigStore } from '@/stores';
import { Button, PageHeader, Segmented, SearchInput, Spinner, Switch, cx } from '~/components/ui';
import { confirm, notify } from '~/components/Toasts';
import { errorMessage } from '~/lib/resource';
import { fmtClock } from '~/lib/format';
import { ErrorLogs, useErrorLogs } from './ErrorLogs';
import type { LogLevel, LogLine } from './parse';
import { useLogStream, type StreamState } from './useLogStream';
import s from './Logs.module.css';

type View = 'stream' | 'errors';
type LevelFilter = 'all' | LogLevel;

const LEVEL_FILTERS: { value: LevelFilter; label: string }[] = [
  { value: 'all', label: 'All' },
  { value: 'info', label: 'Info' },
  { value: 'warn', label: 'Warn' },
  { value: 'error', label: 'Error' },
  { value: 'debug', label: 'Debug' },
];
const RENDER_LIMIT = 2000;

export function LogsPage() {
  const [view, setView] = useState<View>('stream');
  const [following, setFollowing] = useState(true);
  const [level, setLevel] = useState<LevelFilter>('all');
  const [query, setQuery] = useState('');
  const stream = useLogStream(following);
  const { lines, state } = stream;
  const errorLogs = useErrorLogs();

  const counts = useMemo(() => {
    const c: Record<LevelFilter, number> = {
      all: lines.length,
      info: 0,
      warn: 0,
      error: 0,
      debug: 0,
    };
    for (const line of lines) if (line.level) c[line.level]++;
    return c;
  }, [lines]);

  const visible = useMemo(() => {
    const q = query.trim().toLowerCase();
    return lines.filter(
      (line) => (level === 'all' || line.level === level) && (!q || line.raw.toLowerCase().includes(q)),
    );
  }, [lines, level, query]);

  const ready = state.kind === 'ready';
  const clearLogs = () =>
    confirm({
      title: 'Clear logs',
      message: 'Delete the server’s application log files? This cannot be undone.',
      confirmText: 'Clear logs',
      danger: true,
      onConfirm: stream.clear,
    });

  return (
    <div>
      <PageHeader
        title="Logs Viewer"
        meta={headerMeta(view, state, lines.length, errorLogs.data?.length ?? null)}
        actions={
          <>
            <RequestLogToggle />
            {view === 'stream' && state.kind !== 'disabled' && (
              <>
                <Button
                  variant="ghost"
                  icon="trash"
                  onClick={clearLogs}
                  disabled={!ready || lines.length === 0}
                >
                  Clear
                </Button>
                <Button
                  variant="primary"
                  icon={following ? 'pause' : 'play'}
                  onClick={() => setFollowing((v) => !v)}
                  disabled={!ready}
                >
                  {following ? 'Pause' : 'Follow'}
                </Button>
              </>
            )}
          </>
        }
      />

      <div className={s.toolbar}>
        <Segmented<View>
          value={view}
          onChange={setView}
          options={[
            { value: 'stream', label: 'Application log' },
            { value: 'errors', label: 'Request errors' },
          ]}
        />
        {view === 'stream' && state.kind !== 'disabled' && (
          <>
            <Segmented<LevelFilter>
              value={level}
              onChange={setLevel}
              options={LEVEL_FILTERS.map((f) => ({
                value: f.value,
                label: (
                  <>
                    {f.label}
                    {f.value !== 'all' && <span className={s.count}>{counts[f.value]}</span>}
                  </>
                ),
              }))}
            />
            <div className={s.search}>
              <SearchInput value={query} onChange={setQuery} placeholder="Search logs" />
            </div>
          </>
        )}
      </div>

      {view === 'errors' ? (
        <ErrorLogs />
      ) : state.kind === 'disabled' ? (
        <FileLoggingOff />
      ) : (
        <LogViewer
          lines={visible}
          state={state}
          following={following}
          filtered={visible.length !== lines.length}
          onRetry={stream.reload}
        />
      )}
    </div>
  );
}

function headerMeta(view: View, state: StreamState, count: number, errorFiles: number | null) {
  if (view === 'errors') return errorFiles === null ? 'Loading…' : `${errorFiles} failed request logs`;
  switch (state.kind) {
    case 'loading':
      return 'Loading…';
    case 'disabled':
      return 'File logging is off';
    case 'error':
      return 'Could not load';
    case 'ready':
      return `${count.toLocaleString()} lines · updated ${fmtClock(state.updatedAt)}`;
  }
}

function LogViewer({
  lines,
  state,
  following,
  filtered,
  onRetry,
}: {
  lines: LogLine[];
  state: StreamState;
  following: boolean;
  filtered: boolean;
  onRetry: () => void;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const atBottom = useRef(true);
  const shown = lines.length > RENDER_LIMIT ? lines.slice(-RENDER_LIMIT) : lines;

  // Stick to the newest line while following, unless the reader scrolled up.
  useLayoutEffect(() => {
    const el = ref.current;
    if (el && following && atBottom.current) el.scrollTop = el.scrollHeight;
  }, [shown, following]);

  return (
    <section className={s.viewerCard}>
      {state.kind === 'error' && (
        <div className={s.errorBar}>
          <span>{state.message}</span>
          <button type="button" className={s.linkButton} onClick={onRetry}>
            Retry
          </button>
        </div>
      )}
      <div
        ref={ref}
        className={s.viewer}
        onScroll={(e) => {
          const el = e.currentTarget;
          atBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
        }}
      >
        {state.kind === 'loading' ? (
          <div className={s.placeholder}>
            <Spinner /> Loading logs
          </div>
        ) : shown.length === 0 ? (
          <div className={s.placeholder}>{filtered ? 'No lines match the filter.' : 'The log is empty.'}</div>
        ) : (
          <>
            {lines.length > shown.length && (
              <div className={s.truncated}>
                Showing the newest {shown.length.toLocaleString()} of {lines.length.toLocaleString()} lines
              </div>
            )}
            {shown.map((line) => (
              <div key={line.id} className={cx(s.line, line.level && s[`row_${line.level}`])}>
                <span className={s.time} title={line.time}>
                  {line.time ? line.time.slice(11) : ''}
                </span>
                <span className={cx(s.level, line.level && s[`level_${line.level}`])}>
                  {line.level ?? ''}
                </span>
                <span className={s.message}>
                  {line.source && <span className={s.source}>{line.source}</span>}
                  {line.message}
                </span>
              </div>
            ))}
          </>
        )}
      </div>
      <div className={s.footer}>
        <span className={cx(s.liveDot, following && state.kind === 'ready' && s.liveDotOn)} />
        {following ? 'Following new lines' : 'Paused'}
      </div>
    </section>
  );
}

function FileLoggingOff() {
  return (
    <section className={s.offCard}>
      <div className={s.offTitle}>File logging is off</div>
      <p className={s.offBody}>
        The log viewer reads the server’s log files, and this server only logs to the console. Turn on{' '}
        <code>logging-to-file</code> in the config, then refresh this page.
      </p>
      <pre className={s.snippet}>
        {`observability:
  logs:
    logging-to-file: true`}
      </pre>
      <div className={s.offActions}>
        <Link to="/config" className={s.offLink}>
          Open Config Panel
        </Link>
        <span className={s.offHint}>Request error logs are still available in the Request errors tab.</span>
      </div>
    </section>
  );
}

/** observability.logs.request-log: keep a full log file for every request. */
function RequestLogToggle() {
  const config = useConfigStore((st) => st.config);
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    void useConfigStore
      .getState()
      .fetchConfig()
      .catch(() => {});
  }, []);

  const enabled = config?.requestLog ?? false;
  const toggle = async (next: boolean) => {
    setSaving(true);
    try {
      await configApi.updateRequestLog(next);
      useConfigStore.getState().updateConfigValue('request-log', next);
      notify(next ? 'Request logging on' : 'Request logging off', 'success');
    } catch (error) {
      notify(`Could not update request logging: ${errorMessage(error)}`, 'error');
    } finally {
      setSaving(false);
    }
  };

  return (
    <label
      className={s.toggle}
      title="Write a full log file for every request (observability.logs.request-log)"
    >
      Request logging
      <Switch checked={enabled} onChange={toggle} label="Request logging" disabled={!config || saving} />
    </label>
  );
}

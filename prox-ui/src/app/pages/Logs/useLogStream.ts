import { useCallback, useEffect, useRef, useState } from 'react';
import { logsApi, type LogsQuery } from '@/services/api';
import { errorMessage } from '~/lib/resource';
import { notify } from '~/components/Toasts';
import { parseLogLine, type LogLine } from './parse';

const PAGE_SIZE = 2000;
const MAX_LINES = 5000;
const POLL_MS = 2500;

export type StreamState =
  | { kind: 'loading' }
  | { kind: 'ready'; updatedAt: number }
  | { kind: 'disabled' }
  | { kind: 'error'; message: string };

/** Where the next incremental read starts: the server cursor, else the latest timestamp. */
interface Position {
  cursor?: string;
  after?: number;
}

const isFileLoggingDisabled = (error: unknown) => {
  const body = (error as { data?: unknown })?.data;
  const text = `${errorMessage(error)} ${typeof body === 'string' ? body : JSON.stringify(body ?? '')}`;
  return text.toLowerCase().includes('logging to file disabled');
};

function nextQuery({ cursor, after }: Position): LogsQuery {
  if (cursor) return { cursor, limit: PAGE_SIZE };
  if (after) return { after, limit: PAGE_SIZE };
  return { limit: PAGE_SIZE };
}

/** Application log tail: one full read, then incremental reads while following. */
export function useLogStream(following: boolean) {
  const [lines, setLines] = useState<LogLine[]>([]);
  const [state, setState] = useState<StreamState>({ kind: 'loading' });
  const position = useRef<Position>({});
  const nextId = useRef(0);
  const inflight = useRef(false);
  // A full reload (or clear) supersedes any read still in flight.
  const generation = useRef(0);

  const load = useCallback(async (full: boolean) => {
    if (inflight.current && !full) return;
    if (full) {
      generation.current++;
      position.current = {};
    }
    const gen = generation.current;
    const from = position.current;
    inflight.current = true;
    try {
      const page = await logsApi.fetchLogs(nextQuery(from));
      if (gen !== generation.current) return;
      const append = Boolean(from.cursor || from.after) && !page.cursorReset;
      const parsed = page.lines.map((raw) => parseLogLine(raw, nextId.current++));
      setLines((prev) => (append ? [...prev, ...parsed] : parsed).slice(-MAX_LINES));
      position.current = {
        // An explicit empty cursor clears the previous one after a reset.
        cursor: page.nextCursor ?? from.cursor,
        after: page.latestAfter ?? from.after,
      };
      setState({ kind: 'ready', updatedAt: Date.now() });
    } catch (error) {
      if (gen !== generation.current) return;
      if (isFileLoggingDisabled(error)) {
        setLines([]);
        setState({ kind: 'disabled' });
      } else {
        setState({ kind: 'error', message: errorMessage(error) });
      }
    } finally {
      if (gen === generation.current) inflight.current = false;
    }
  }, []);

  useEffect(() => {
    void load(true);
    const onRefresh = () => void load(true);
    window.addEventListener('prox:refresh', onRefresh);
    return () => window.removeEventListener('prox:refresh', onRefresh);
  }, [load]);

  // Keep polling through a failed read: a server restart or network blip should not stop following.
  const live = following && (state.kind === 'ready' || state.kind === 'error');
  useEffect(() => {
    if (!live) return;
    const id = window.setInterval(() => {
      if (document.visibilityState !== 'hidden') void load(false);
    }, POLL_MS);
    return () => window.clearInterval(id);
  }, [live, load]);

  const clear = async () => {
    generation.current++;
    try {
      await logsApi.clearLogs();
      setLines([]);
      notify('Logs cleared', 'success');
    } catch (error) {
      notify(`Could not clear logs: ${errorMessage(error)}`, 'error');
    }
    await load(true);
  };

  return { lines, state, reload: () => load(true), clear };
}

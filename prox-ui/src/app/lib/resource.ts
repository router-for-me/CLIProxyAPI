import { useEffect } from 'react';
import { create, type StoreApi, type UseBoundStore } from 'zustand';
import { apiClient } from '@/services/api';

export type Resource<T> = {
  data: T | null;
  error: string | null;
  loading: boolean;
  updatedAt: number | null;
  refresh: () => Promise<void>;
};

export const errorMessage = (error: unknown): string =>
  error instanceof Error ? error.message : typeof error === 'string' ? error : 'Request failed';

/** The management connection a value was read from; it changes on every login and logout. */
export const connectionRevision = () => apiClient.getConnectionRevision();

/**
 * A shared, cached async value. Every page that reads the same backend list
 * shares one store, and the topbar refresh event reloads whatever is mounted.
 *
 * The cache belongs to one management connection: data read from a previous
 * login is dropped before it can render, and a late response from it is ignored.
 * A refresh requested while one is in flight runs again afterwards, so a caller
 * that just wrote something always gets a list read after its write.
 */
export function createResource<T>(fetcher: () => Promise<T>) {
  type State = Resource<T> & { revision: number };
  let inflight: Promise<void> | null = null;
  let again = false;
  const empty = { data: null, error: null, loading: false, updatedAt: null };

  const store: UseBoundStore<StoreApi<State>> = create<State>((set, get) => {
    /** Reads once; true when the connection changed meanwhile and the read must be redone. */
    const run = async (): Promise<boolean> => {
      const startedOn = connectionRevision();
      // A new connection starts from nothing rather than showing the old one's data.
      if (get().revision !== startedOn) set({ ...empty, revision: startedOn });
      set({ loading: true });
      try {
        const data = await fetcher();
        if (startedOn === connectionRevision()) set({ data, error: null, updatedAt: Date.now() });
      } catch (error) {
        if (startedOn === connectionRevision()) set({ error: errorMessage(error) });
      } finally {
        set({ loading: false });
      }
      return startedOn !== connectionRevision();
    };
    return {
      ...empty,
      revision: connectionRevision(),
      refresh: () => {
        if (inflight) {
          again = true;
          return inflight;
        }
        inflight = (async () => {
          try {
            let changed: boolean;
            do {
              again = false;
              changed = await run();
            } while (again || changed);
          } finally {
            inflight = null;
          }
        })();
        return inflight;
      },
    };
  });

  function useResource(): Resource<T> {
    const state = store();
    const stale = state.revision !== connectionRevision();
    useEffect(() => {
      // refresh() queues behind a read still running for an earlier connection.
      const { data, revision, refresh } = store.getState();
      if (data === null || revision !== connectionRevision()) void refresh();
      const onRefresh = () => void store.getState().refresh();
      window.addEventListener('prox:refresh', onRefresh);
      return () => window.removeEventListener('prox:refresh', onRefresh);
    }, [stale]);
    return stale ? { ...empty, loading: true, refresh: state.refresh } : state;
  }
  /** The underlying store, for tests and non-React callers. */
  useResource.store = store;
  return useResource;
}

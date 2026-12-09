import { useEffect } from 'react';
import { create, type StoreApi, type UseBoundStore } from 'zustand';

export type Resource<T> = {
  data: T | null;
  error: string | null;
  loading: boolean;
  updatedAt: number | null;
  refresh: () => Promise<void>;
};

export const errorMessage = (error: unknown): string =>
  error instanceof Error ? error.message : typeof error === 'string' ? error : 'Request failed';

/**
 * A shared, cached async value. Every page that reads the same backend list
 * shares one store, and the topbar refresh event reloads whatever is mounted.
 */
export function createResource<T>(fetcher: () => Promise<T>): () => Resource<T> {
  let inflight: Promise<void> | null = null;
  const store: UseBoundStore<StoreApi<Resource<T>>> = create<Resource<T>>((set) => ({
    data: null,
    error: null,
    loading: false,
    updatedAt: null,
    refresh: () => {
      inflight ??= (async () => {
        set({ loading: true });
        try {
          set({ data: await fetcher(), error: null, updatedAt: Date.now() });
        } catch (error) {
          set({ error: errorMessage(error) });
        } finally {
          set({ loading: false });
          inflight = null;
        }
      })();
      return inflight;
    },
  }));

  return function useResource() {
    const state = store();
    useEffect(() => {
      const { data, loading, refresh } = store.getState();
      if (data === null && !loading) void refresh();
      const onRefresh = () => void store.getState().refresh();
      window.addEventListener('prox:refresh', onRefresh);
      return () => window.removeEventListener('prox:refresh', onRefresh);
    }, []);
    return state;
  };
}

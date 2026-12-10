import { useEffect } from 'react';
import { create } from 'zustand';
import { authFilesApi } from '@/services/api';
import { errorMessage } from '~/lib/resource';

export type Served =
  | { status: 'loading' }
  | { status: 'error'; error: string }
  | { status: 'ready'; models: string[] };

interface ServedStore {
  byName: Record<string, Served>;
  set: (name: string, served: Served) => void;
}

const useStore = create<ServedStore>((set) => ({
  byName: {},
  set: (name, served) => set((st) => ({ byName: { ...st.byName, [name]: served } })),
}));

const CONCURRENCY = 4;

async function load(names: readonly string[]) {
  const { set } = useStore.getState();
  for (const name of names) set(name, { status: 'loading' });
  const queue = [...names];
  await Promise.all(
    Array.from({ length: Math.min(CONCURRENCY, queue.length) }, async () => {
      for (let name = queue.shift(); name; name = queue.shift()) {
        try {
          const models = await authFilesApi.getModelsForAuthFile(name);
          set(name, { status: 'ready', models: models.map((model) => model.id).filter(Boolean) });
        } catch (error) {
          set(name, { status: 'error', error: errorMessage(error) });
        }
      }
    })
  );
}

/** Model ids each credential file serves, from GET /credentials/models, cached per session. */
export function useServedModels(names: readonly string[]): Record<string, Served> {
  const byName = useStore((st) => st.byName);
  const key = [...new Set(names)].sort().join('|');

  useEffect(() => {
    const unique = key ? key.split('|') : [];
    const known = useStore.getState().byName;
    const missing = unique.filter((name) => !known[name]);
    if (missing.length) void load(missing);
    const reload = () => void load(unique);
    window.addEventListener('prox:refresh', reload);
    return () => window.removeEventListener('prox:refresh', reload);
  }, [key]);

  return byName;
}

/** Ready model lists only, keyed by file name, for matching. */
export const readyModels = (byName: Readonly<Record<string, Served>>): Record<string, string[]> =>
  Object.fromEntries(
    Object.entries(byName).flatMap(([name, served]) => (served.status === 'ready' ? [[name, served.models]] : []))
  );

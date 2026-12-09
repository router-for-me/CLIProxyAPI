import { create } from 'zustand';

export type Theme = 'dark' | 'light';
const KEY = 'prox-theme';

const apply = (theme: Theme) => document.documentElement.setAttribute('data-theme', theme);

const initial: Theme = (() => {
  try {
    return localStorage.getItem(KEY) === 'light' ? 'light' : 'dark';
  } catch {
    return 'dark';
  }
})();
apply(initial);

export const useTheme = create<{ theme: Theme; toggle: () => void }>((set, get) => ({
  theme: initial,
  toggle: () => {
    const theme: Theme = get().theme === 'dark' ? 'light' : 'dark';
    apply(theme);
    try {
      localStorage.setItem(KEY, theme);
    } catch {
      /* private mode: theme still applies for this session */
    }
    set({ theme });
  },
}));

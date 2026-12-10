import type { Overrides, SettingValue } from './settings';

/** The user's unsaved work. `revision` counts edits, so a file read can tell it is stale. */
export type Edits = { draft: string; overrides: Overrides; revision: number };

export type EditAction =
  | { type: 'draft'; text: string }
  | { type: 'setting'; id: string; value: SettingValue; original: SettingValue }
  | { type: 'discard'; view: 'settings' | 'yaml'; text: string }
  /** A file read finished. `since` is the revision when the read started. */
  | { type: 'loaded'; text: string; since: number }
  /** Put back the values of a failed save without dropping newer edits. */
  | { type: 'restore'; overrides: Overrides };

export const NO_EDITS: Edits = { draft: '', overrides: {}, revision: 0 };

export function editsReducer(state: Edits, action: EditAction): Edits {
  switch (action.type) {
    case 'draft':
      return { ...state, draft: action.text, revision: state.revision + 1 };
    case 'setting': {
      const overrides = { ...state.overrides };
      if (action.value === action.original) delete overrides[action.id];
      else overrides[action.id] = action.value;
      return { ...state, overrides, revision: state.revision + 1 };
    }
    case 'discard':
      return action.view === 'yaml' ? { ...state, draft: action.text } : { ...state, overrides: {} };
    case 'loaded':
      // An edit made while the file was in flight is newer than the file.
      return action.since === state.revision ? { ...state, draft: action.text, overrides: {} } : state;
    case 'restore':
      return { ...state, overrides: { ...action.overrides, ...state.overrides } };
  }
}

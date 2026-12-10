import { expect, test } from 'bun:test';
import { NO_EDITS, editsReducer, type EditAction, type Edits } from './edits';

const run = (state: Edits, ...actions: EditAction[]) => actions.reduce(editsReducer, state);
const loaded = run(NO_EDITS, { type: 'loaded', text: 'debug: false\n', since: 0 });

test('a reload replaces the draft and clears settings when nothing was edited meanwhile', () => {
  const edited = run(loaded, { type: 'setting', id: 'debug', value: true, original: false });
  const since = edited.revision;
  const after = run(edited, { type: 'loaded', text: 'debug: true\n', since });
  expect(after.draft).toBe('debug: true\n');
  expect(after.overrides).toEqual({});
});

test('a reload that started before an edit keeps the edit', () => {
  const since = loaded.revision;
  const after = run(
    loaded,
    { type: 'draft', text: 'debug: true\n' },
    { type: 'setting', id: 'debug', value: true, original: false },
    { type: 'loaded', text: 'debug: false\n', since }
  );
  expect(after.draft).toBe('debug: true\n');
  expect(after.overrides).toEqual({ debug: true });
});

test('restoring a failed save keeps settings edited during the reload', () => {
  const since = loaded.revision;
  const after = run(
    loaded,
    { type: 'setting', id: 'strategy', value: 'fill-first', original: 'round-robin' },
    { type: 'loaded', text: 'debug: false\n', since },
    { type: 'restore', overrides: { debug: true } }
  );
  expect(after.overrides).toEqual({ debug: true, strategy: 'fill-first' });
});

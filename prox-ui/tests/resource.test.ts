import { expect, mock, test } from 'bun:test';

let revision = 1;
mock.module('@/services/api', () => ({ apiClient: { getConnectionRevision: () => revision } }));
const { createResource } = await import('../src/app/lib/resource');

test('a response read on an earlier login is dropped', async () => {
  const releases: ((v: string) => void)[] = [];
  const useThing = createResource(() => new Promise<string>((r) => releases.push(r)));
  const done = useThing.store.getState().refresh();
  revision = 2; // signed out and into another server while the read was in flight
  releases[0]('server A data');
  for (let i = 0; i < 5 && releases.length < 2; i++) await Promise.resolve();
  expect(useThing.store.getState().data).toBeNull();
  releases[1]('server B data');
  await done;
});

test('a refresh during a read runs again afterwards', async () => {
  let calls = 0;
  const releases: ((v: number) => void)[] = [];
  const useThing = createResource(() => new Promise<number>((r) => { calls++; releases.push(r); }));
  const first = useThing.store.getState().refresh();
  const second = useThing.store.getState().refresh(); // e.g. right after a write
  releases[0](1);
  await Promise.resolve(); await Promise.resolve(); await Promise.resolve();
  releases[1]?.(2);
  await Promise.all([first, second]);
  expect(calls).toBe(2);
  expect(useThing.store.getState().data).toBe(2);
});

test('a login during a read from the previous login still loads the new data', async () => {
  revision = 10;
  const releases: ((v: string) => void)[] = [];
  const useThing = createResource(() => new Promise<string>((r) => releases.push(r)));
  const done = useThing.store.getState().refresh();
  revision = 11;
  releases[0]('old server');
  for (let i = 0; i < 5 && releases.length < 2; i++) await Promise.resolve();
  releases[1]('new server');
  await done;
  expect(useThing.store.getState().data).toBe('new server');
});

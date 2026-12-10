import { expect, test } from 'bun:test';
import { createBindSessions } from './bindSessions';

const deferred = <T>() => {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((res, rej) => ((resolve = res), (reject = rej)));
  return { promise, resolve, reject };
};

/** A fake backend that logs calls and lets the test decide when each one returns. */
function fakeServer() {
  const log: string[] = [];
  const starts: ReturnType<typeof deferred<{ state: string }>>[] = [];
  const cancels: ReturnType<typeof deferred<void>>[] = [];
  const api = (name: string) => ({
    start: () => {
      log.push(`start ${name}`);
      const call = deferred<{ state: string }>();
      starts.push(call);
      return call.promise;
    },
    cancel: (state: string) => {
      log.push(`cancel ${state}`);
      const call = deferred<void>();
      cancels.push(call);
      return call.promise;
    },
  });
  return { log, starts, cancels, api };
}

const flush = () => new Promise((resolve) => setTimeout(resolve, 0));

test('a restart during starting waits for the first response and its cancel', async () => {
  const sessions = createBindSessions();
  const server = fakeServer();
  const first = sessions.begin(server.api('a'));
  await flush();
  expect(server.log).toEqual(['start a']);

  const second = sessions.begin(server.api('b'));
  await flush();
  expect(server.log).toEqual(['start a']);

  server.starts[0].resolve({ state: 's1' });
  expect(await first.response).toBeNull();
  await flush();
  expect(server.log).toEqual(['start a', 'cancel s1']);

  server.cancels[0].resolve();
  await flush();
  expect(server.log).toEqual(['start a', 'cancel s1', 'start b']);
  server.starts[1].resolve({ state: 's2' });
  expect(await second.response).toEqual({ state: 's2' });
});

test('a restart while waiting cancels the live session before starting again', async () => {
  const sessions = createBindSessions();
  const server = fakeServer();
  const first = sessions.begin(server.api('a'));
  await flush();
  server.starts[0].resolve({ state: 's1' });
  expect(await first.response).toEqual({ state: 's1' });

  sessions.begin(server.api('b'));
  await flush();
  expect(server.log).toEqual(['start a', 'cancel s1']);
  // A failed cancel still lets the next start go.
  server.cancels[0].reject(new Error('network'));
  await flush();
  expect(server.log).toEqual(['start a', 'cancel s1', 'start b']);
});

test('a completed or failed session has nothing to cancel', async () => {
  const sessions = createBindSessions();
  const server = fakeServer();
  const done = sessions.begin(server.api('a'));
  await flush();
  server.starts[0].resolve({ state: 's1' });
  await done.response;
  done.complete();

  const failed = sessions.begin(server.api('b'));
  await flush();
  server.starts[1].reject(new Error('boom'));
  await expect(failed.response).rejects.toThrow('boom');
  await flush();

  sessions.begin(server.api('c'));
  await flush();
  expect(server.log).toEqual(['start a', 'start b', 'start c']);
});

test('a session ended before its turn never starts', async () => {
  const sessions = createBindSessions();
  const server = fakeServer();
  sessions.begin(server.api('a'));
  await flush();
  const skipped = sessions.begin(server.api('b'));
  skipped.end();
  sessions.begin(server.api('c'));

  server.starts[0].resolve({ state: 's1' });
  await flush();
  server.cancels[0].resolve();
  expect(await skipped.response).toBeNull();
  await flush();
  expect(server.log).toEqual(['start a', 'cancel s1', 'start c']);
});

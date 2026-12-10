import { expect, test } from 'bun:test';
import { createOAuthAttempts } from './attempts';

/** Runs scheduled callbacks on demand instead of on a clock. */
function manualScheduler() {
  const queue = new Map<number, () => void>();
  let next = 0;
  return {
    setTimeout: (callback: () => void) => (queue.set(++next, callback), next),
    clearTimeout: (timer: number) => void queue.delete(timer),
    async tick() {
      const [timer, callback] = [...queue][0];
      queue.delete(timer);
      callback();
      for (let i = 0; i < 5; i++) await Promise.resolve();
    },
  };
}

test('polling continues after a failed check when asked to, and stops when told', async () => {
  const scheduler = manualScheduler();
  const attempt = createOAuthAttempts(scheduler).begin('codex');
  const responses = [new Error('blip'), 'wait', new Error('down')];
  const seen: string[] = [];
  attempt.poll(
    async () => {
      const next = responses.shift();
      if (next instanceof Error) throw next;
      return next;
    },
    (result) => (seen.push(String(result)), true),
    (error) => (seen.push((error as Error).message), seen.length < 3),
    1000
  );
  await scheduler.tick();
  await scheduler.tick();
  expect(attempt.isPolling()).toBe(true);
  await scheduler.tick();
  expect(seen).toEqual(['blip', 'wait', 'down']);
  expect(attempt.isPolling()).toBe(false);
});

import { describe, expect, test } from 'bun:test';
import {
  HOUR_MS,
  appendSample,
  buildPool,
  burnRate,
  projectAccount,
  type Account,
} from '../src/app/features/quota/model';

const now = Date.UTC(2026, 11, 9, 12);
const account = (over: Partial<Account> = {}): Account => ({
  id: 'a',
  label: 'a',
  weight: 1,
  remaining: 80,
  resetAtMs: now + 10 * HOUR_MS,
  periodHours: 168,
  ...over,
});

describe('burnRate', () => {
  test('averages drops over the trailing window', () => {
    const samples = [
      { t: now - 3 * HOUR_MS, r: 90 },
      { t: now - HOUR_MS, r: 84 },
      { t: now, r: 81 },
    ];
    expect(burnRate(samples, now, 3)).toBeCloseTo(3);
  });

  test('ignores refills inside the window', () => {
    const samples = [
      { t: now - 2 * HOUR_MS, r: 4 },
      { t: now - HOUR_MS, r: 100 },
      { t: now, r: 98 },
    ];
    expect(burnRate(samples, now, 3)).toBeCloseTo(1);
  });

  test('is zero without enough history', () => {
    expect(burnRate([{ t: now, r: 50 }], now, 3)).toBe(0);
  });
});

describe('projectAccount', () => {
  test('drains to zero, then refills at the reset', () => {
    const { points, emptyAt } = projectAccount(account({ remaining: 20 }), 5, now, now + 12 * HOUR_MS);
    expect(emptyAt).toBe(now + 4 * HOUR_MS);
    const refill = points.findIndex((p) => p.t === now + 10 * HOUR_MS && p.v === 100);
    expect(refill).toBeGreaterThan(0);
    expect(points[refill - 1]).toEqual({ t: now + 10 * HOUR_MS, v: 0 });
    expect(points.at(-1)).toEqual({ t: now + 12 * HOUR_MS, v: 90 });
  });

  test('repeats resets every period', () => {
    const { resets } = projectAccount(account({ periodHours: 5 }), 0, now, now + 21 * HOUR_MS);
    expect(resets.map((t) => (t - now) / HOUR_MS)).toEqual([10, 15, 20]);
  });
});

describe('buildPool', () => {
  test('sums weighted accounts and reports the refill jump', () => {
    const accounts = [
      account({ id: 'a', label: 'a', remaining: 50 }),
      account({ id: 'b', label: 'b', remaining: 30, weight: 2, resetAtMs: now + 20 * HOUR_MS }),
      account({ id: 'c', label: 'c', remaining: null }),
    ];
    const pool = buildPool(accounts, {}, {
      now,
      from: now - 24 * HOUR_MS,
      to: now + 48 * HOUR_MS,
      burnWindowHours: 3,
      usageFactor: 1,
    });
    expect(pool.capacity).toBe(400);
    expect(pool.current).toBe(110);
    expect(pool.measured).toBe(2);
    expect(pool.jumps[0]).toEqual({ t: now + 10 * HOUR_MS, delta: 50 });
    expect(pool.jumps[1]).toEqual({ t: now + 20 * HOUR_MS, delta: 140 });
    expect(pool.emptyAt).toBeNull();
  });

  test('finds the first account to run dry', () => {
    const history = {
      a: [{ t: now - 2 * HOUR_MS, r: 30 }],
      b: [{ t: now - 2 * HOUR_MS, r: 90 }],
    };
    const accounts = [account({ id: 'a', label: 'a', remaining: 20 }), account({ id: 'b', label: 'b', remaining: 88 })];
    const pool = buildPool(accounts, history, {
      now,
      from: now - 24 * HOUR_MS,
      to: now + 48 * HOUR_MS,
      burnWindowHours: 3,
      usageFactor: 1,
    });
    expect(pool.burnPerHour).toBeCloseTo(6);
    expect(pool.firstEmpty).toEqual({ label: 'a', at: now + 4 * HOUR_MS });
    expect(pool.recorded[0]).toEqual({ t: now - 2 * HOUR_MS, v: 120 });
  });
});

test('appendSample drops duplicates and old samples', () => {
  const kept = appendSample([{ t: now - 10 * HOUR_MS, r: 1 }, { t: now - 30_000, r: 5 }], { t: now, r: 5 }, 5 * HOUR_MS);
  expect(kept).toEqual([{ t: now - 30_000, r: 5 }]);
});

import { describe, expect, test } from 'bun:test';
import { buildKiroLane, calendarMonthHours, isKiroFile, parseKiroLimits } from '../src/app/features/quota/kiro';

describe('Kiro quota lane', () => {
  test('parses the kiro-limits route body', () => {
    expect(
      parseKiroLimits({
        plan_used: 950,
        plan_limit: 1000,
        remaining_percent: 5,
        reset_at: '2026-01-01T00:00:00Z',
        overage_used: 150.5,
        overage_cap: 500,
      })
    ).toEqual({
      planUsed: 950,
      planLimit: 1000,
      remainingPercent: 5,
      resetAtMs: Date.UTC(2026, 0, 1),
      overageUsed: 150.5,
      overageCap: 500,
    });
    expect(parseKiroLimits({ reset_at: null, remaining_percent: 140 })).toMatchObject({
      resetAtMs: null,
      remainingPercent: 100,
    });
  });

  test('a month window is the length of the current calendar month', () => {
    expect(calendarMonthHours(Date.UTC(2026, 1, 10))).toBe(28 * 24);
    expect(calendarMonthHours(Date.UTC(2028, 1, 10))).toBe(29 * 24);
    expect(calendarMonthHours(Date.UTC(2026, 0, 31, 23))).toBe(31 * 24);
    expect(calendarMonthHours(Date.UTC(2026, 3, 1))).toBe(30 * 24);
  });

  test('builds a monthly lane anchored at the reset', () => {
    const limits = parseKiroLimits({
      plan_used: 950,
      plan_limit: 1000,
      remaining_percent: 5,
      reset_at: '2026-01-01T00:00:00Z',
      overage_used: 125,
      overage_cap: 500,
    });
    const lane = buildKiroLane('kiro.json', 'me@example.com', limits, Date.UTC(2025, 11, 20));
    expect(lane).toMatchObject({
      name: 'kiro.json',
      provider: 'kiro',
      remaining: 5,
      anchorMs: Date.UTC(2026, 0, 1),
      periodHours: 31 * 24,
      limits: [
        { label: 'Monthly credits', remaining: 5 },
        { label: 'Overage', remaining: 75 },
      ],
    });
    expect(lane.groupName).toBeUndefined();
  });

  test('recognizes kiro credential files by type or provider', () => {
    expect(isKiroFile({ name: 'a.json', type: 'kiro' })).toBe(true);
    expect(isKiroFile({ name: 'a.json', provider: 'Kiro' })).toBe(true);
    expect(isKiroFile({ name: 'a.json', type: 'claude' })).toBe(false);
  });
});

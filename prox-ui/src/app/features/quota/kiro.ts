import type { AuthFileItem } from '@/types';
import type { Lane } from './useQuota';

/** Monthly credit limit of one Kiro credential, from GET /credentials/kiro-limits. */
export interface KiroLimits {
  planUsed: number;
  planLimit: number;
  /** Unused share of the plan allowance, 0..100. */
  remainingPercent: number;
  resetAtMs: number | null;
  overageUsed: number;
  overageCap: number;
}

export const isKiroFile = (file: AuthFileItem): boolean =>
  [file.type, file.provider].some((value) => String(value ?? '').toLowerCase() === 'kiro');

const num = (value: unknown): number => (typeof value === 'number' && Number.isFinite(value) ? value : 0);

export function parseKiroLimits(raw: unknown): KiroLimits {
  const record = (raw && typeof raw === 'object' ? raw : {}) as Record<string, unknown>;
  const resetAtMs = typeof record.reset_at === 'string' ? Date.parse(record.reset_at) : NaN;
  return {
    planUsed: num(record.plan_used),
    planLimit: num(record.plan_limit),
    remainingPercent: Math.min(100, Math.max(0, num(record.remaining_percent))),
    resetAtMs: Number.isFinite(resetAtMs) ? resetAtMs : null,
    overageUsed: num(record.overage_used),
    overageCap: num(record.overage_cap),
  };
}

/** Hours in the UTC calendar month containing `t` (Kiro resets at UTC midnight on the 1st). */
export function calendarMonthHours(t: number): number {
  const d = new Date(t);
  const start = Date.UTC(d.getUTCFullYear(), d.getUTCMonth(), 1);
  const end = Date.UTC(d.getUTCFullYear(), d.getUTCMonth() + 1, 1);
  return (end - start) / 3_600_000;
}

/** One monthly-credit lane per Kiro credential, shaped like the vendored providers' lanes. */
export function buildKiroLane(name: string, displayName: string, limits: KiroLimits, now: number): Lane {
  const overage =
    limits.overageCap > 0
      ? [{ label: 'Overage', remaining: Math.max(0, 100 - (100 * limits.overageUsed) / limits.overageCap) }]
      : [];
  return {
    name,
    displayName,
    provider: 'kiro',
    anchorMs: limits.resetAtMs,
    periodHours: calendarMonthHours(now),
    remaining: limits.remainingPercent,
    limits: [{ label: 'Monthly credits', remaining: limits.remainingPercent }, ...overage],
    resetCredits: [],
  };
}

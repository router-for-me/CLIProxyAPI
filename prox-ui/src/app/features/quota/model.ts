/**
 * Quota pool model: pure functions over account snapshots and recorded samples.
 *
 * A pool is every account of one provider. Each account contributes up to
 * `weight * 100` percent. Recorded history comes from samples the browser kept
 * on earlier refreshes. The projection assumes each account keeps its own burn
 * rate (scaled by the "future usage" factor) and refills to 100% at each reset.
 */

import { buildTimelineLane, buildTimelineLanes, type TimelineLaneInput } from '@/features/quota/quotaTimelineModel';
import type { DevinQuotaState } from '@/types';

export function buildQuotaLanes(input: TimelineLaneInput) {
  if (input.provider !== 'devin' || input.quota?.status !== 'success') {
    return buildTimelineLanes(input);
  }

  const quota = input.quota as DevinQuotaState;
  const windows = quota.windows.filter((window) => window.remainingPercent !== null);
  const measuredQuota = windows.some((window) => window.resetAtMs !== null) ? { ...quota, windows } : quota;
  const lane = buildTimelineLane({ ...input, quota: measuredQuota });
  if (lane.periodHours === 24) {
    return [{ ...lane, name: JSON.stringify([lane.name, 'daily']) }];
  }
  return [lane];
}

export const HOUR_MS = 3_600_000;
export const DAY_MS = 24 * HOUR_MS;

export interface Account {
  id: string;
  label: string;
  weight: number;
  /** Remaining percent of the account's main window, 0..100. Null when unreported. */
  remaining: number | null;
  /** Next reset instant of that window. */
  resetAtMs: number | null;
  /** Window length; resets repeat every period after `resetAtMs`. */
  periodHours: number | null;
}

export interface Sample {
  t: number;
  /** Remaining percent, 0..100. */
  r: number;
}

export type History = Record<string, Sample[]>;

export interface Point {
  t: number;
  v: number;
}

export interface Jump {
  t: number;
  /** Pool percent returned at this instant. */
  delta: number;
}

export interface AccountProjection {
  account: Account;
  burnPerHour: number;
  recorded: Point[];
  projected: Point[];
  emptyAt: number | null;
}

export interface Pool {
  capacity: number;
  current: number;
  measured: number;
  burnPerHour: number;
  recorded: Point[];
  projected: Point[];
  jumps: Jump[];
  emptyAt: number | null;
  firstEmpty: { label: string; at: number } | null;
  nextReset: Jump | null;
  accounts: AccountProjection[];
}

const clamp = (v: number) => Math.min(100, Math.max(0, v));

/**
 * Percent per hour consumed over the trailing window. Upward steps are resets
 * and are ignored, so a refill inside the window doesn't read as negative burn.
 */
export function burnRate(samples: readonly Sample[], now: number, windowHours: number): number {
  const from = now - windowHours * HOUR_MS;
  const inWindow = samples.filter((s) => s.t <= now && s.t >= from);
  const before = samples.filter((s) => s.t < from).at(-1);
  const series = before ? [before, ...inWindow] : inWindow;
  if (series.length < 2) return 0;
  let used = 0;
  for (let i = 1; i < series.length; i++) {
    const drop = series[i - 1].r - series[i].r;
    if (drop > 0) used += drop;
  }
  const start = Math.max(series[0].t, from);
  const hours = (series[series.length - 1].t - start) / HOUR_MS;
  return hours < 0.25 ? 0 : used / hours;
}

/** Reset instants of one account inside (from, to]. */
export function resetsIn(account: Account, from: number, to: number): number[] {
  const { resetAtMs, periodHours } = account;
  if (resetAtMs === null) return [];
  const period = (periodHours ?? 0) * HOUR_MS;
  const out: number[] = [];
  let t = resetAtMs;
  // A stale reset instant (already passed) rolls forward by whole periods.
  if (period > 0) while (t <= from) t += period;
  for (; t <= to; t += period) {
    if (t > from) out.push(t);
    if (period <= 0) break;
  }
  return out;
}

/** The window's next reset after `now`; a stale reset instant rolls forward by whole periods. */
export function nextResetAfter(
  window: Pick<Account, 'resetAtMs' | 'periodHours'>,
  now: number
): number | null {
  if (window.resetAtMs === null) return null;
  const period = (window.periodHours ?? 0) * HOUR_MS;
  let t = window.resetAtMs;
  if (period > 0) while (t <= now) t += period;
  return t;
}

/** Piecewise-linear future of one account from `now` to `to`, with vertical refills. */
export function projectAccount(
  account: Account,
  burnPerHour: number,
  now: number,
  to: number
): { points: Point[]; emptyAt: number | null; resets: number[] } {
  if (account.remaining === null) return { points: [], emptyAt: null, resets: [] };
  const resets = resetsIn(account, now, to);
  const points: Point[] = [{ t: now, v: account.remaining }];
  let emptyAt: number | null = null;
  let t = now;
  let v = account.remaining;
  const advance = (until: number) => {
    if (burnPerHour > 0 && v > 0) {
      const zeroAt = t + (v / burnPerHour) * HOUR_MS;
      if (zeroAt < until) {
        points.push({ t: zeroAt, v: 0 });
        emptyAt ??= zeroAt;
        v = 0;
      } else {
        v = clamp(v - (burnPerHour * (until - t)) / HOUR_MS);
      }
    }
    t = until;
    points.push({ t, v });
  };
  for (const reset of resets) {
    advance(reset);
    v = 100;
    points.push({ t, v });
  }
  advance(to);
  return { points, emptyAt, resets };
}

/** Value of a step/linear series at `t` (linear between points, held at the ends). */
export function valueAt(points: readonly Point[], t: number): number {
  if (points.length === 0) return 0;
  if (t <= points[0].t) return points[0].v;
  for (let i = points.length - 1; i >= 0; i--) {
    if (points[i].t <= t) {
      const next = points[i + 1];
      if (!next || next.t === points[i].t) return points[i].v;
      return points[i].v + ((next.v - points[i].v) * (t - points[i].t)) / (next.t - points[i].t);
    }
  }
  return points[0].v;
}

/** Sum of series, evaluated at every breakpoint so kinks and refills stay exact. */
function sumSeries(series: { points: Point[]; weight: number }[], from: number, to: number): Point[] {
  const times = new Set<number>();
  for (const s of series) for (const p of s.points) if (p.t >= from && p.t <= to) times.add(p.t);
  const sorted = [...times].sort((a, b) => a - b);
  const out: Point[] = [];
  for (const t of sorted) {
    // A vertical step has two points at one instant: emit the value before and after.
    const before = series.reduce((sum, s) => sum + s.weight * valueBefore(s.points, t), 0);
    const after = series.reduce((sum, s) => sum + s.weight * valueAt(s.points, t), 0);
    if (before !== after) out.push({ t, v: before });
    out.push({ t, v: after });
  }
  return out;
}

/** At a vertical step the first point at `t` is the value arriving there. */
function valueBefore(points: readonly Point[], t: number): number {
  const first = points.find((p) => p.t === t);
  return first ? first.v : valueAt(points, t);
}

export interface PoolOptions {
  now: number;
  from: number;
  to: number;
  burnWindowHours: number;
  usageFactor: number;
}

export function buildPool(accounts: readonly Account[], history: History, opts: PoolOptions): Pool {
  const { now, from, to, burnWindowHours, usageFactor } = opts;
  const measured = accounts.filter((a) => a.remaining !== null);
  const projections: AccountProjection[] = measured.map((account) => {
    const samples = [
      ...(history[account.id] ?? []).filter((s) => s.t < now),
      { t: now, r: account.remaining as number },
    ];
    const burn = burnRate(samples, now, burnWindowHours);
    const recorded = samples.filter((s) => s.t >= from).map((s) => ({ t: s.t, v: s.r }));
    const future = projectAccount(account, burn * usageFactor, now, to);
    return { account, burnPerHour: burn, recorded, projected: future.points, emptyAt: future.emptyAt };
  });

  const weighted = (pick: (p: AccountProjection) => Point[]) =>
    projections.map((p) => ({ points: pick(p), weight: p.account.weight }));

  // Recorded pool starts where the oldest account history starts; each account
  // holds its first sample backwards so a late-added account doesn't read as a refill.
  const recorded = sumSeries(weighted((p) => p.recorded), from, now);
  const projected = sumSeries(weighted((p) => p.projected), now, to);

  const jumps: Jump[] = [];
  for (let i = 1; i < projected.length; i++) {
    const prev = projected[i - 1];
    const cur = projected[i];
    if (cur.t === prev.t && cur.v > prev.v + 0.5) jumps.push({ t: cur.t, delta: cur.v - prev.v });
  }

  const emptyAt = projected.find((p) => p.v <= 0.001 && p.t >= now)?.t ?? null;
  const firstEmpty = projections
    .filter((p) => p.emptyAt !== null)
    .sort((a, b) => (a.emptyAt as number) - (b.emptyAt as number))[0];

  return {
    capacity: accounts.reduce((sum, a) => sum + a.weight * 100, 0),
    current: projections.reduce((sum, p) => sum + p.account.weight * (p.account.remaining as number), 0),
    measured: measured.length,
    burnPerHour: projections.reduce((sum, p) => sum + p.account.weight * p.burnPerHour, 0),
    recorded,
    projected,
    jumps,
    emptyAt,
    firstEmpty: firstEmpty ? { label: firstEmpty.account.label, at: firstEmpty.emptyAt as number } : null,
    nextReset: jumps[0] ?? null,
    accounts: projections,
  };
}

/** Pool burn in %/h per bucket, for the drain-rate view. */
export function drainSeries(points: readonly Point[], bucketMs: number): Point[] {
  if (points.length < 2) return [];
  const out: Point[] = [];
  const start = points[0].t;
  const end = points[points.length - 1].t;
  for (let t = start; t < end; t += bucketMs) {
    const t1 = Math.min(end, t + bucketMs);
    let used = 0;
    for (let i = 1; i < points.length; i++) {
      const a = points[i - 1];
      const b = points[i];
      if (b.t <= t || a.t >= t1 || b.t === a.t) continue;
      const lo = Math.max(a.t, t);
      const hi = Math.min(b.t, t1);
      const drop = ((a.v - b.v) * (hi - lo)) / (b.t - a.t);
      if (drop > 0) used += drop;
    }
    const hours = (t1 - t) / HOUR_MS;
    if (hours > 0) {
      out.push({ t, v: used / hours });
      out.push({ t: t1, v: used / hours });
    }
  }
  return out;
}

/** Append a sample, dropping near-duplicates and anything older than `keepMs`. */
export function appendSample(samples: readonly Sample[], sample: Sample, keepMs: number): Sample[] {
  const kept = samples.filter((s) => s.t >= sample.t - keepMs && s.t < sample.t);
  const last = kept.at(-1);
  if (last && sample.t - last.t < 60_000 && last.r === sample.r) return kept;
  return [...kept, sample];
}

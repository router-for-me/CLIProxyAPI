import { useId, useLayoutEffect, useRef, useState, type PointerEvent } from 'react';
import { fmtDayTick, fmtWeekdayTime } from '~/lib/format';
import { DAY_MS, valueAt, type Jump, type Point } from './model';
import s from './QuotaPage.module.css';

export interface ChartSeries {
  id: string;
  color: string;
  recorded: Point[];
  projected: Point[];
  /** Thin, translucent line used for per-account overlays. */
  faint?: boolean;
  label?: string;
}

interface Props {
  series: ChartSeries[];
  from: number;
  to: number;
  now: number;
  yMax: number;
  formatY: (v: number) => string;
  jumps?: Jump[];
  emptyAt?: number | null;
  fill?: boolean;
}

const M = { left: 62, right: 14, top: 34, bottom: 34 };
const PLOT_H = 224;
/** Room one "Tue 9" day label needs. */
const DAY_LABEL_W = 48;

function clip(points: Point[], from: number, to: number): Point[] {
  if (points.length === 0) return [];
  const out: Point[] = [];
  const first = points[0].t;
  const last = points[points.length - 1].t;
  if (last < from || first > to) return [];
  if (first < from) out.push({ t: from, v: valueAt(points, from) });
  for (const p of points) if (p.t >= from && p.t <= to) out.push(p);
  if (last > to) out.push({ t: to, v: valueAt(points, to) });
  return out;
}

export function PoolChart({ series, from, to, now, yMax, formatY, jumps = [], emptyAt, fill = true }: Props) {
  const ref = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(900);
  const [hover, setHover] = useState<number | null>(null);
  const gradientId = useId();

  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const observer = new ResizeObserver(([entry]) => setWidth(entry.contentRect.width));
    observer.observe(el);
    setWidth(el.clientWidth);
    return () => observer.disconnect();
  }, []);

  const plotW = Math.max(100, width - M.left - M.right);
  const height = M.top + PLOT_H + M.bottom;
  const x = (t: number) => M.left + ((t - from) / (to - from)) * plotW;
  const y = (v: number) => M.top + PLOT_H - (Math.min(Math.max(v, 0), yMax) / (yMax || 1)) * PLOT_H;
  const path = (points: Point[]) =>
    points.map((p, i) => `${i ? 'L' : 'M'}${x(p.t).toFixed(1)},${y(p.v).toFixed(1)}`).join('');

  const days: number[] = [];
  const firstMidnight = new Date(from);
  firstMidnight.setHours(0, 0, 0, 0);
  for (let t = firstMidnight.getTime(); t < to; t += DAY_MS) days.push(t);
  // Label every Nth day so labels never overlap on narrow plots.
  const labelEvery = Math.max(1, Math.ceil(DAY_LABEL_W / ((plotW * DAY_MS) / (to - from))));

  const nowVisible = now >= from && now <= to;
  const primary = series[0];
  const lead = primary ? [...clip(primary.recorded, from, to), ...clip(primary.projected, from, to)] : [];

  // Jump labels: skip any that would collide with the previous one.
  const labels: { x: number; y: number; text: string }[] = [];
  for (const jump of jumps) {
    if (jump.t < from || jump.t > to || !primary) continue;
    const jx = x(jump.t);
    const jy = y(valueAt(primary.projected, jump.t + 1)) - 8;
    const prev = labels.at(-1);
    if (prev && Math.abs(prev.x - jx) < 44 && Math.abs(prev.y - jy) < 14) continue;
    labels.push({ x: jx, y: Math.max(12, jy), text: `+${Math.round(jump.delta)}%` });
  }

  const onMove = (event: PointerEvent<SVGSVGElement>) => {
    const rect = event.currentTarget.getBoundingClientRect();
    const px = event.clientX - rect.left;
    if (px < M.left || px > M.left + plotW) return setHover(null);
    setHover(from + ((px - M.left) / plotW) * (to - from));
  };

  const hoverValue = (sr: ChartSeries, t: number) =>
    t <= now ? (sr.recorded.length && t >= sr.recorded[0].t ? valueAt(sr.recorded, t) : null) : valueAt(sr.projected, t);

  return (
    <div ref={ref} className={s.chart}>
      <svg
        width={width}
        height={height}
        onPointerMove={onMove}
        onPointerLeave={() => setHover(null)}
        role="img"
        aria-label="Quota over time"
      >
        <defs>
          <linearGradient id={gradientId} x1="0" x2="0" y1="0" y2="1">
            <stop offset="0%" stopColor={primary?.color ?? 'transparent'} stopOpacity="0.16" />
            <stop offset="100%" stopColor={primary?.color ?? 'transparent'} stopOpacity="0.01" />
          </linearGradient>
        </defs>

        {[0, 0.5, 1].map((f) => (
          <g key={f}>
            <line x1={M.left} x2={M.left + plotW} y1={y(yMax * f)} y2={y(yMax * f)} className={s.grid} />
            <text x={M.left - 12} y={y(yMax * f) + 4} textAnchor="end" className={s.axis}>
              {formatY(yMax * f)}
            </text>
          </g>
        ))}
        {days.map((t, i) => (
          <g key={t}>
            {t > from && <line x1={x(t)} x2={x(t)} y1={M.top} y2={M.top + PLOT_H} className={s.gridV} />}
            {i % labelEvery === 0 && t + DAY_MS / 2 > from && t + DAY_MS / 2 < to && (
              <text x={x(t + DAY_MS / 2)} y={M.top + PLOT_H + 22} textAnchor="middle" className={s.axis}>
                {fmtDayTick(t + DAY_MS / 2)}
              </text>
            )}
          </g>
        ))}

        {fill && lead.length > 1 && (
          <path
            d={`${path(lead)}L${x(lead[lead.length - 1].t)},${y(0)}L${x(lead[0].t)},${y(0)}Z`}
            fill={`url(#${gradientId})`}
          />
        )}

        {nowVisible && (
          <g>
            <line x1={x(now)} x2={x(now)} y1={M.top - 6} y2={M.top + PLOT_H + 30} className={s.nowLine} />
            <text x={x(now)} y={M.top - 12} textAnchor="middle" className={s.axis}>
              Now
            </text>
          </g>
        )}

        {series.map((sr) => {
          const recorded = clip(sr.recorded, from, to);
          const projected = clip(sr.projected, from, to);
          const width = sr.faint ? 1.25 : 2;
          const opacity = sr.faint ? 0.75 : 1;
          return (
            <g key={sr.id} opacity={opacity}>
              {recorded.length > 1 && (
                <path d={path(recorded)} fill="none" stroke={sr.color} strokeWidth={width} strokeLinejoin="round" />
              )}
              {projected.length > 1 && (
                <path
                  d={path(projected)}
                  fill="none"
                  stroke={sr.color}
                  strokeWidth={width}
                  strokeDasharray="6 5"
                  strokeLinejoin="round"
                />
              )}
            </g>
          );
        })}

        {labels.map((label) => (
          <text key={`${label.x}-${label.text}`} x={label.x} y={label.y} textAnchor="middle" className={s.jumpLabel}>
            {label.text}
          </text>
        ))}

        {primary && nowVisible && primary.projected.length > 0 && (
          <circle cx={x(now)} cy={y(primary.projected[0].v)} r={4} fill={primary.color} className={s.nowDot} />
        )}

        {emptyAt && emptyAt >= from && emptyAt < to && (
          <g>
            <text x={x(emptyAt)} y={y(0) - 14} textAnchor="middle" className={s.emptyLabel}>
              {emptyAt <= now + 60_000 ? 'Empty now' : `Empty ${fmtWeekdayTime(emptyAt)}`}
            </text>
            <circle cx={x(emptyAt)} cy={y(0)} r={5} className={s.emptyDot} />
          </g>
        )}

        {hover !== null && (
          <line x1={x(hover)} x2={x(hover)} y1={M.top} y2={M.top + PLOT_H} className={s.hoverLine} />
        )}
      </svg>
      {hover !== null && (
        <div
          className={s.tooltip}
          style={{ left: Math.min(x(hover) + 12, width - 200), top: M.top }}
        >
          <div className={s.tooltipTime}>
            {fmtWeekdayTime(hover)} · {hover <= now ? 'recorded' : 'projected'}
          </div>
          {series.slice(0, 8).map((sr) => {
            const v = hoverValue(sr, hover);
            return (
              <div key={sr.id} className={s.tooltipRow}>
                <span className={s.tooltipSwatch} style={{ background: sr.color }} />
                <span className={s.tooltipName}>{sr.label ?? 'Pool'}</span>
                <span className="tnum">{v === null ? '—' : formatY(v)}</span>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}

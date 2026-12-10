import { useLayoutEffect, useRef, useState, type PointerEvent } from 'react';
import type { RecentRequestBucket } from '@/utils/recentRequests';
import { fmtTime } from '~/lib/format';
import { BUCKET_MINUTES } from './useDashboard';
import s from './Dashboard.module.css';

const M = { left: 62, right: 14, top: 18, bottom: 34 };
const PLOT_H = 180;
const STEPS = [1, 2, 4, 5, 10];

/** Round up to a value whose half is still a whole number on a readable step. */
function axisMax(peak: number): number {
  if (peak <= 0) return 4;
  const magnitude = 10 ** Math.floor(Math.log10(peak));
  const step = STEPS.find((c) => peak / magnitude <= c) ?? 10;
  return Math.max(2, Math.ceil((step * magnitude) / 2) * 2);
}

/** "16:40-16:50" → "16:40"; unlabeled buckets count back from now. */
function bucketLabel(bucket: RecentRequestBucket, index: number, count: number, now: number) {
  const start = bucket.time?.split('-')[0];
  if (start) return { start, range: bucket.time!.replace('-', '–') };
  const t = now - (count - index) * BUCKET_MINUTES * 60_000;
  return { start: fmtTime(t), range: `${fmtTime(t)}–${fmtTime(t + BUCKET_MINUTES * 60_000)}` };
}

export function ActivityChart({ buckets, now }: { buckets: RecentRequestBucket[]; now: number }) {
  const ref = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(900);
  const [hover, setHover] = useState<number | null>(null);

  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const observer = new ResizeObserver(([entry]) => setWidth(entry.contentRect.width));
    observer.observe(el);
    setWidth(el.clientWidth);
    return () => observer.disconnect();
  }, []);

  const count = buckets.length;
  const plotW = Math.max(100, width - M.left - M.right);
  const slot = plotW / Math.max(1, count);
  const barW = Math.max(2, Math.min(28, slot * 0.62));
  const peak = Math.max(0, ...buckets.map((b) => b.success + b.failed));
  const yMax = axisMax(peak);
  const y = (v: number) => M.top + PLOT_H - (Math.min(v, yMax) / yMax) * PLOT_H;
  const labelEvery = Math.max(1, Math.ceil(64 / slot));

  const onMove = (event: PointerEvent<SVGSVGElement>) => {
    const px = event.clientX - event.currentTarget.getBoundingClientRect().left - M.left;
    const index = Math.floor(px / slot);
    setHover(px >= 0 && index < count ? index : null);
  };

  const hovered = hover === null ? null : buckets[hover];

  return (
    <div ref={ref} className={s.chart}>
      <svg
        width={width}
        height={M.top + PLOT_H + M.bottom}
        onPointerMove={onMove}
        onPointerLeave={() => setHover(null)}
        role="img"
        aria-label="Requests per 10 minutes"
      >
        {[0, 0.5, 1].map((f) => (
          <g key={f}>
            <line x1={M.left} x2={M.left + plotW} y1={y(yMax * f)} y2={y(yMax * f)} className={s.grid} />
            <text x={M.left - 12} y={y(yMax * f) + 4} textAnchor="end" className={s.axis}>
              {yMax * f}
            </text>
          </g>
        ))}

        {buckets.map((bucket, i) => {
          const cx = M.left + slot * (i + 0.5);
          const x = cx - barW / 2;
          const total = bucket.success + bucket.failed;
          const failTop = y(bucket.failed);
          const top = y(total);
          const label = i % labelEvery === 0 && bucketLabel(bucket, i, count, now).start;
          return (
            <g key={i} opacity={hover === null || hover === i ? 1 : 0.45}>
              {hover === i && (
                <rect x={M.left + slot * i} y={M.top} width={slot} height={PLOT_H} className={s.hoverBand} />
              )}
              {bucket.success > 0 && (
                <rect x={x} y={top} width={barW} height={failTop - top} rx={2} className={s.barSuccess} />
              )}
              {bucket.failed > 0 && (
                <rect x={x} y={failTop} width={barW} height={y(0) - failTop} rx={2} className={s.barFailed} />
              )}
              {total === 0 && <rect x={x} y={y(0) - 2} width={barW} height={2} rx={1} className={s.barIdle} />}
              {label && (
                <text x={cx} y={M.top + PLOT_H + 22} textAnchor="middle" className={s.axis}>
                  {label}
                </text>
              )}
            </g>
          );
        })}

        {peak === 0 && (
          <text x={M.left + plotW / 2} y={M.top + PLOT_H / 2} textAnchor="middle" className={s.chartNote}>
            No requests in this window
          </text>
        )}
      </svg>

      {hovered && hover !== null && (
        <div className={s.tooltip} style={{ left: Math.min(M.left + slot * (hover + 1) + 8, width - 190), top: M.top }}>
          <div className={s.tooltipTime}>{bucketLabel(hovered, hover, count, now).range}</div>
          <div className={s.tooltipRow}>
            <span className={s.swatch} data-tone="success" />
            <span className={s.tooltipName}>Succeeded</span>
            <span className="tnum">{hovered.success}</span>
          </div>
          <div className={s.tooltipRow}>
            <span className={s.swatch} data-tone="failed" />
            <span className={s.tooltipName}>Failed</span>
            <span className="tnum">{hovered.failed}</span>
          </div>
        </div>
      )}
    </div>
  );
}

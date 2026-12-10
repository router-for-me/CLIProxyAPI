import type { RecentRequestBucket } from '@/utils/recentRequests';
import s from './AuthFilesPage.module.css';

const HEIGHT = 18;

/** One bar per 10-minute bucket; the failed share is stacked on top in red. */
export function Sparkline({ buckets }: { buckets: RecentRequestBucket[] }) {
  const peak = Math.max(1, ...buckets.map((b) => b.success + b.failed));
  const total = buckets.reduce((sum, b) => sum + b.success + b.failed, 0);
  return (
    <div className={s.spark} aria-label={`${total} requests in the recent window`}>
      {buckets.map((b, i) => {
        const count = b.success + b.failed;
        const height = count ? Math.max(3, Math.round((count / peak) * HEIGHT)) : 2;
        const failedHeight = count ? Math.round((b.failed / count) * height) : 0;
        return (
          <span
            key={i}
            className={count ? s.sparkBar : s.sparkIdle}
            style={{ height }}
            title={`${b.time ?? ''}  ${b.success} ok · ${b.failed} failed`.trim()}
          >
            {failedHeight > 0 && <span className={s.sparkFail} style={{ height: failedHeight }} />}
          </span>
        );
      })}
    </div>
  );
}

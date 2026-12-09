const pad = (n: number) => String(n).padStart(2, '0');

export const fmtPercent = (v: number) => `${Math.round(v)}%`;

/** "15h 49m", "2d 18h", "12m". */
export function fmtDuration(ms: number): string {
  const minutes = Math.max(0, Math.round(ms / 60_000));
  const d = Math.floor(minutes / 1440);
  const h = Math.floor((minutes % 1440) / 60);
  const m = minutes % 60;
  if (d > 0) return h ? `${d}d ${h}h` : `${d}d`;
  if (h > 0) return m ? `${h}h ${m}m` : `${h}h`;
  return `${m}m`;
}

const weekday = new Intl.DateTimeFormat(undefined, { weekday: 'short' });
const time = new Intl.DateTimeFormat(undefined, { hour: 'numeric', minute: '2-digit' });
const monthDay = new Intl.DateTimeFormat(undefined, { month: 'short', day: 'numeric' });
const full = new Intl.DateTimeFormat(undefined, {
  month: 'short',
  day: 'numeric',
  hour: 'numeric',
  minute: '2-digit',
});

/** "Tue 10:00 AM" */
export const fmtWeekdayTime = (t: number) => `${weekday.format(t)} ${time.format(t)}`;
/** "Fri 23" */
export const fmtDayTick = (t: number) => `${weekday.format(t)} ${new Date(t).getDate()}`;
/** "Oct 23" */
export const fmtMonthDay = (t: number) => monthDay.format(t);
export const fmtDateTime = (t: number) => full.format(t);
export const fmtTime = (t: number) => time.format(t);

export function fmtRelative(t: number, now = Date.now()): string {
  const diff = t - now;
  if (Math.abs(diff) < 45_000) return 'just now';
  return diff > 0 ? `in ${fmtDuration(diff)}` : `${fmtDuration(-diff)} ago`;
}

export const fmtClock = (t: number) => {
  const d = new Date(t);
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
};

export function fmtBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(1)} MB`;
}

/** n•••@gmail.com */
export function maskEmail(value: string): string {
  const at = value.indexOf('@');
  if (at < 1) return value.length > 4 ? `${value.slice(0, 2)}•••${value.slice(-2)}` : value;
  return `${value.charAt(0)}•••${value.slice(at)}`;
}

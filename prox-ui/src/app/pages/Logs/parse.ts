export type LogLevel = 'debug' | 'info' | 'warn' | 'error';

export interface LogLine {
  id: number;
  raw: string;
  /** "2026-12-09 17:30:11" when the line carries one. */
  time?: string;
  level?: LogLevel;
  /** "gin_logger.go:58" */
  source?: string;
  message: string;
}

// CPA lines look like: [2026-12-09 17:30:11] [a1b2c3d4] [info ] [gin_logger.go:58] 200 | 1.2ms | GET "/v1/models"
const TIMESTAMP = /^\[?(\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2})(?:\.\d+)?\]?\s*/;
const REQUEST_ID = /^\[(?:[a-f0-9]{8}|-{8})\]\s*/i;
const SOURCE = /^\[([^\]\s]+\.go:\d+)\]\s*/;
// Longer names first, and the name must end at a word boundary: `[warning]` is not `[warn` + `ing]`.
const LEVEL = /^\[?(warning|trace|debug|info|warn|error|fatal|panic)\b\s*\]?\s*/i;

const LEVELS: Record<string, LogLevel> = {
  trace: 'debug',
  debug: 'debug',
  info: 'info',
  warn: 'warn',
  warning: 'warn',
  error: 'error',
  fatal: 'error',
  panic: 'error',
};

export function parseLogLine(raw: string, id: number): LogLine {
  let rest = raw;
  const time = rest.match(TIMESTAMP);
  if (time) rest = rest.slice(time[0].length);
  const requestId = rest.match(REQUEST_ID);
  if (requestId) rest = rest.slice(requestId[0].length);
  const level = rest.match(LEVEL);
  if (level) rest = rest.slice(level[0].length);
  const source = rest.match(SOURCE);
  if (source) rest = rest.slice(source[0].length);
  return {
    id,
    raw,
    time: time?.[1].replace('T', ' '),
    level: level ? LEVELS[level[1].toLowerCase()] : inferLevel(raw),
    source: source?.[1],
    message: rest,
  };
}

function inferLevel(raw: string): LogLevel | undefined {
  if (/\b(?:error|fatal|panic)\b/i.test(raw)) return 'error';
  if (/\bwarn(?:ing)?\b/i.test(raw)) return 'warn';
  return undefined;
}

import { expect, test } from 'bun:test';
import { parseLogLine } from './parse';

test('reads a full CPA line', () => {
  const line = parseLogLine('[2026-12-09 17:30:11] [a1b2c3d4] [info ] [gin_logger.go:58] 200 | GET "/v1/models"', 1);
  expect(line).toMatchObject({
    time: '2026-12-09 17:30:11',
    level: 'info',
    source: 'gin_logger.go:58',
    message: '200 | GET "/v1/models"',
  });
});

test('takes the whole level name, not a shorter prefix of it', () => {
  expect(parseLogLine('[warning] disk full', 1)).toMatchObject({ level: 'warn', message: 'disk full' });
  expect(parseLogLine('[2026-12-09 17:30:11] [WARNING] disk full', 1)).toMatchObject({
    level: 'warn',
    message: 'disk full',
  });
  expect(parseLogLine('[warn] disk full', 1)).toMatchObject({ level: 'warn', message: 'disk full' });
});

test('a word that only starts with a level name is message text', () => {
  expect(parseLogLine('information about startup', 1)).toMatchObject({
    level: undefined,
    message: 'information about startup',
  });
  expect(parseLogLine('errors: 0', 1)).toMatchObject({ message: 'errors: 0' });
});

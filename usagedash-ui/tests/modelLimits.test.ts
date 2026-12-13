import { describe, expect, test } from 'bun:test';
import { normalizeModelGroups } from '../src/app/features/modelUsage/api';
import {
  buildModelSuggestions,
  groupPatterns,
  laneGroupCovers,
  normalizeModelId,
  parseModelPatterns,
  selectGroupMembers,
  windowLabel,
} from '../src/app/features/modelUsage/logic';
import type { Lane, QuotaEntry, QuotaType } from '../src/app/features/quota/useQuota';

const lane = (name: string, provider: QuotaType, groupName?: string): Lane => ({
  name,
  displayName: name,
  provider,
  groupName,
  anchorMs: null,
  periodHours: 168,
  remaining: 50,
  limits: [],
  resetCredits: [],
});

const loaded = (file: string, type: QuotaType, lanes: Lane[]): QuotaEntry => ({
  key: file,
  file: { name: file },
  type,
  status: 'success',
  lanes,
  fetchedAt: 0,
});

describe('model groups', () => {
  test('normalizes the groups endpoint body and drops unnamed groups', () => {
    expect(
      normalizeModelGroups({
        groups: [{ name: ' Claude Opus 5.5 ' }, { name: 'GPT', models: ['gpt-5*', 3] }, { models: ['x'] }],
      })
    ).toEqual([
      { name: 'Claude Opus 5.5', models: [] },
      { name: 'GPT', models: ['gpt-5*'] },
    ]);
    expect(normalizeModelGroups(null)).toEqual([]);
  });

  test('derives patterns like the backend: normalized, the name when none are set', () => {
    expect(groupPatterns({ name: 'Claude Opus 5.5', models: [] })).toEqual(['claude-opus-5-5']);
    expect(groupPatterns({ name: 'x', models: ['Gemini 4 Neon', 'gemini-4*', ' '] })).toEqual([
      'gemini-4-neon',
      'gemini-4*',
    ]);
  });

  test('parses comma or newline separated patterns', () => {
    expect(parseModelPatterns(' claude-opus-5-5, claude-opus-5*\n,claude-opus-5-5 ')).toEqual([
      'claude-opus-5-5',
      'claude-opus-5*',
    ]);
    expect(parseModelPatterns('  ')).toEqual([]);
  });

  test('normalizes model ids like the backend', () => {
    expect(normalizeModelId('Claude Opus 5.5')).toBe('claude-opus-5-5');
    expect(normalizeModelId('devin/claude-opus-5-5')).toBe('claude-opus-5-5');
    expect(normalizeModelId('claude-opus-5-5-thinking')).toBe('claude-opus-5-5');
    expect(normalizeModelId('claude_opus_5.5(high)')).toBe('claude-opus-5-5');
    expect(normalizeModelId('--gpt..5--')).toBe('gpt-5');
    expect(normalizeModelId('gemini-4-neon-xhigh')).toBe('gemini-4-neon');
    expect(normalizeModelId('claude-opus-5-5-low')).toBe('claude-opus-5-5');
    expect(normalizeModelId('gpt-5.1-codex-max')).toBe('gpt-5-1-codex-max');
  });
});

describe('Antigravity quota group coverage', () => {
  test('the family word must lead the model id', () => {
    expect(laneGroupCovers('Claude', 'claude-opus-5-5-thinking')).toBe(true);
    expect(laneGroupCovers('Claude', 'gemini-4-neon')).toBe(false);
    expect(laneGroupCovers('Gemini', 'gemini-4-neon')).toBe(true);
  });

  test('extra words like Pro or Flash must appear in the model id', () => {
    expect(laneGroupCovers('Gemini 3 Pro', 'gemini-3-pro-high')).toBe(true);
    expect(laneGroupCovers('Gemini 3 Pro', 'gemini-3-flash')).toBe(false);
    expect(laneGroupCovers('Gemini Flash', 'gemini-4-neon')).toBe(false);
    expect(laneGroupCovers('Gemini Models', 'gemini-4-neon')).toBe(true);
  });

  test('alternatives in one label each cover their own family', () => {
    expect(laneGroupCovers('Claude / GPT-OSS', 'gpt-oss-120b')).toBe(true);
    expect(laneGroupCovers('Claude and GPT-OSS', 'claude-sonnet-5')).toBe(true);
    expect(laneGroupCovers('Claude / GPT-OSS', 'gpt-5-5')).toBe(false);
  });
});

describe('selectGroupMembers', () => {
  const antigravity = loaded('ag.json', 'antigravity', [
    lane('ag-claude', 'antigravity', 'Claude'),
    lane('ag-pro', 'antigravity', 'Gemini 3 Pro'),
    lane('ag-neon', 'antigravity', 'Gemini Neon'),
  ]);
  const devin = loaded('devin.json', 'devin', [lane('devin', 'devin')]);
  const kiro = loaded('kiro.json', 'kiro', [lane('kiro', 'kiro')]);
  const claude = loaded('claude.json', 'claude', [lane('claude', 'claude')]);
  const failed: QuotaEntry = { key: 'cc2.json', file: { name: 'cc2.json' }, type: 'claude', status: 'error', error: 'HTTP 401' };
  const served = {
    // Antigravity serves only effort variants, never the bare model id.
    'ag.json': ['claude-opus-5-5-high', 'claude-opus-5-5-low', 'gemini-4-neon-xhigh', 'gemini-4-neon-low', 'gemini-3-pro-high'],
    'devin.json': ['devin/gemini-4-neon', 'devin/claude-opus-5-5'],
    'kiro.json': ['claude-opus-5.5', 'claude-sonnet-5'],
    'claude.json': ['claude-opus-5-5'],
    'cc2.json': ['claude-opus-5-5'],
  };
  const entries = [antigravity, devin, kiro, claude, failed];
  const lanesOf = (members: ReturnType<typeof selectGroupMembers>) =>
    members.map((m) => [m.entry.key, m.lanes.map((l) => l.name)]);

  test('Gemini 4 Neon merges the Antigravity Neon lane with Devin', () => {
    expect(lanesOf(selectGroupMembers(entries, served, { name: 'Gemini 4 Neon', models: [] }))).toEqual([
      ['ag.json', ['ag-neon']],
      ['devin.json', ['devin']],
    ]);
  });

  test('Claude Opus 5.5 merges Kiro, Claude Code and Devin, keeping failed accounts without lanes', () => {
    expect(lanesOf(selectGroupMembers(entries, served, { name: 'Claude Opus 5.5', models: [] }))).toEqual([
      ['ag.json', ['ag-claude']],
      ['devin.json', ['devin']],
      ['kiro.json', ['kiro']],
      ['claude.json', ['claude']],
      ['cc2.json', []],
    ]);
  });

  test('credentials whose served models are unknown or unrelated are left out', () => {
    expect(lanesOf(selectGroupMembers(entries, { 'kiro.json': ['claude-sonnet-5'] }, { name: 'x', models: ['claude-sonnet*'] }))).toEqual([
      ['kiro.json', ['kiro']],
    ]);
    expect(selectGroupMembers(entries, served, { name: 'GPT 5.5', models: [] })).toEqual([]);
  });

  test('an Antigravity credential whose quota groups miss the model contributes nothing', () => {
    const onlyClaude = loaded('ag.json', 'antigravity', [lane('ag-claude', 'antigravity', 'Claude')]);
    expect(selectGroupMembers([onlyClaude], served, { name: 'Gemini 4 Neon', models: [] })).toEqual([]);
  });
});

describe('model limits helpers', () => {
  test('names window lengths', () => {
    expect(windowLabel(5)).toBe('5h');
    expect(windowLabel(24)).toBe('daily');
    expect(windowLabel(168)).toBe('weekly');
    expect(windowLabel(24 * 28)).toBe('monthly');
    expect(windowLabel(24 * 31)).toBe('monthly');
    expect(windowLabel(48)).toBe('2d');
    expect(windowLabel(null)).toBe('—');
  });

  test('suggests uncovered served models merged by normalized id, widest served first', () => {
    const served = [
      { provider: 'Kiro', models: ['claude-opus-5.5', 'claude-sonnet-5'] },
      { provider: 'Devin', models: ['devin/claude-opus-5-5', 'devin/gpt-5.5'] },
      { provider: 'Kiro', models: ['claude-opus-5-5-thinking'] },
    ];
    expect(buildModelSuggestions(served, [{ name: 'Sonnet', models: ['claude-sonnet*'] }])).toEqual([
      { name: 'claude-opus-5-5', providers: ['Kiro', 'Devin'] },
      { name: 'gpt-5-5', providers: ['Devin'] },
    ]);
  });

  test('never suggests an existing group name, so quick add cannot overwrite its patterns', () => {
    expect(buildModelSuggestions([{ provider: 'Codex', models: ['gpt-5'] }], [{ name: 'gpt-5', models: ['azure-gpt-5'] }])).toEqual([]);
  });
});

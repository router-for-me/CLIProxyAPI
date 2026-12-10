import { describe, expect, test } from 'bun:test';
import {
  priorityTierLabel,
  priorityTierValue,
  resolvePriorityTier,
} from '../src/app/features/authFiles/priorityTier';

describe('priority tiers', () => {
  test('maps the backend tier values and treats a missing priority as normal', () => {
    expect(resolvePriorityTier(100)).toEqual({ kind: 'tier', id: 'preference', value: 100 });
    expect(resolvePriorityTier(0)).toEqual({ kind: 'tier', id: 'normal', value: 0 });
    expect(resolvePriorityTier(undefined)).toEqual({ kind: 'tier', id: 'normal', value: 0 });
    expect(resolvePriorityTier(-100)).toEqual({ kind: 'tier', id: 'reserve', value: -100 });
    expect(resolvePriorityTier(7)).toEqual({ kind: 'custom', value: 7 });
  });

  test('round-trips tier ids to the values the backend stores', () => {
    expect(priorityTierValue('preference')).toBe(100);
    expect(priorityTierValue('normal')).toBe(0);
    expect(priorityTierValue('reserve')).toBe(-100);
  });

  test('labels tiers and custom values', () => {
    expect(priorityTierLabel(resolvePriorityTier(100))).toBe('Preference');
    expect(priorityTierLabel(resolvePriorityTier(undefined))).toBe('Normal');
    expect(priorityTierLabel(resolvePriorityTier(-100))).toBe('Reserve');
    expect(priorityTierLabel(resolvePriorityTier(5))).toBe('Priority 5');
  });
});

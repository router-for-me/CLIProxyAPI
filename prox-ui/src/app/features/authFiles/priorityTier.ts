/** Named priority tiers stored by the backend (sdk/cliproxy/auth/priority.go). */
export const PRIORITY_TIERS = [
  { id: 'preference', label: 'Preference', value: 100 },
  { id: 'normal', label: 'Normal', value: 0 },
  { id: 'reserve', label: 'Reserve', value: -100 },
] as const;

export type PriorityTierId = (typeof PRIORITY_TIERS)[number]['id'];

export type PriorityTier =
  | { kind: 'tier'; id: PriorityTierId; value: number }
  | { kind: 'custom'; value: number };

export const PRIORITY_TIER_HELP =
  'Requests use the highest tier with an available account; balancing and quota-reset pacing only compare accounts within one tier.';

/** Maps a stored priority to its tier. A missing priority is the normal tier. */
export const resolvePriorityTier = (priority: number | undefined): PriorityTier => {
  const value = priority ?? 0;
  const tier = PRIORITY_TIERS.find((entry) => entry.value === value);
  return tier ? { kind: 'tier', id: tier.id, value } : { kind: 'custom', value };
};

export const priorityTierValue = (id: PriorityTierId): number =>
  PRIORITY_TIERS.find((entry) => entry.id === id)?.value ?? 0;

export const priorityTierLabel = (tier: PriorityTier): string =>
  tier.kind === 'tier'
    ? (PRIORITY_TIERS.find((entry) => entry.id === tier.id)?.label ?? tier.id)
    : `Priority ${tier.value}`;

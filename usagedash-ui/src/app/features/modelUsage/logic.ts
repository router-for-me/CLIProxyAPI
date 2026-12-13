import type { Lane, QuotaEntry } from '../quota/useQuota';

/** A user-defined model, stored server-side. Empty `models` matches by name. */
export interface ModelGroup {
  name: string;
  models: string[];
}

/** Splits the "patterns" field on commas and newlines, trimming and de-duplicating. */
export const parseModelPatterns = (text: string): string[] => {
  const seen = new Set<string>();
  const patterns: string[] = [];
  for (const part of text.split(/[,\n]/)) {
    const pattern = part.trim();
    if (!pattern || seen.has(pattern)) continue;
    seen.add(pattern);
    patterns.push(pattern);
  }
  return patterns;
};

/**
 * Reasoning-effort variants Antigravity appends to its model ids ("gemini-4-neon-xhigh"). "max"
 * is left out because it names distinct models such as gpt-5.1-codex-max.
 */
const EFFORT_SUFFIX = /-(minimal|low|medium|high|xhigh)$/;

/**
 * Mirrors the backend's modelusage.NormalizeModel: lowercase, provider prefix ("devin/"),
 * thinking suffixes ("(high)", "-thinking") and effort suffixes ("-xhigh") removed, and ".",
 * "_", spaces turned into "-".
 */
export const normalizeModelId = (model: string): string => {
  let value = model.trim().toLowerCase();
  const slash = value.lastIndexOf('/');
  if (slash >= 0) value = value.slice(slash + 1);
  const paren = value.indexOf('(');
  if (paren >= 0) value = value.slice(0, paren);
  const dashed = value.replace(/[._ -]+/g, '-').replace(/^-+|-+$/g, '').replace(EFFORT_SUFFIX, '');
  return dashed.endsWith('-thinking') ? dashed.slice(0, -'-thinking'.length) : dashed;
};

/** Mirrors the backend's groupPatterns: normalized patterns, the name when none are set. */
export const groupPatterns = (group: ModelGroup): string[] =>
  (group.models.length > 0 ? group.models : [group.name]).flatMap((raw) => {
    const trimmed = raw.trim();
    const wildcard = trimmed.endsWith('*');
    const normalized = normalizeModelId(wildcard ? trimmed.slice(0, -1) : trimmed);
    if (!normalized) return [];
    return [wildcard ? `${normalized}*` : normalized];
  });

const matchesPattern = (pattern: string, normalized: string): boolean =>
  pattern.endsWith('*') ? normalized.startsWith(pattern.slice(0, -1)) : normalized === pattern;

/** Whether a provider model id belongs to a group with these (normalized) patterns. */
export const matchesGroup = (patterns: readonly string[], modelId: string): boolean => {
  const normalized = normalizeModelId(modelId);
  return normalized !== '' && patterns.some((pattern) => matchesPattern(pattern, normalized));
};

/** Words in a quota group label that name no model family or variant. */
const LABEL_FILLER = new Set(['models', 'model', 'quota', 'group']);

/**
 * Whether an Antigravity quota group ("Claude", "Gemini 3 Pro", "Claude / GPT-OSS") covers a
 * model id: the label's first word is the model's family, and every further word ("Pro",
 * "Flash", "3") appears in the model id. "/", "+", "&", "," and "and" separate alternatives.
 */
export function laneGroupCovers(groupName: string, modelId: string): boolean {
  const model = normalizeModelId(modelId).split('-');
  return groupName.split(/[/+&,]|\band\b/i).some((alternative) => {
    const words = normalizeModelId(alternative)
      .split('-')
      .filter((word) => word && !LABEL_FILLER.has(word));
    return words.length > 0 && words[0] === model[0] && words.every((word) => model.includes(word));
  });
}

export interface GroupMember {
  entry: QuotaEntry;
  /** The entry's lanes that limit this model; empty while the entry is not loaded. */
  lanes: Lane[];
}

/**
 * The quota accounts that can serve a group's model. A credential belongs when any model it
 * serves matches the group; of its lanes, those with a quota group name (Antigravity) count only
 * when that group covers one of the matching models. Entries still loading or failed are kept
 * without lanes so the page can show their state.
 */
export function selectGroupMembers(
  entries: readonly QuotaEntry[],
  servedByFile: Readonly<Record<string, readonly string[] | undefined>>,
  group: ModelGroup
): GroupMember[] {
  const patterns = groupPatterns(group);
  const members: GroupMember[] = [];
  for (const entry of entries) {
    const matched = (servedByFile[entry.file.name] ?? []).filter((id) => matchesGroup(patterns, id));
    if (matched.length === 0) continue;
    if (entry.status !== 'success') {
      members.push({ entry, lanes: [] });
      continue;
    }
    const lanes = entry.lanes.filter(
      (lane) => !lane.groupName || matched.some((id) => laneGroupCovers(lane.groupName as string, id))
    );
    if (lanes.length > 0) members.push({ entry, lanes });
  }
  return members;
}

/** "5h", "daily", "weekly", "monthly", or "—" when the window length is unknown. */
export function windowLabel(periodHours: number | null): string {
  if (!periodHours || periodHours <= 0) return '—';
  if (periodHours === 24) return 'daily';
  if (periodHours === 24 * 7) return 'weekly';
  if (periodHours >= 28 * 24 && periodHours <= 31 * 24) return 'monthly';
  if (periodHours > 24 && periodHours % 24 === 0) return `${periodHours / 24}d`;
  return `${Math.round(periodHours)}h`;
}

export interface ModelSuggestion {
  /** Normalized model id; adding it as a group name with no patterns matches it by name. */
  name: string;
  providers: string[];
}

/**
 * Quick-add suggestions from the model ids credentials serve: one per normalized id that no
 * existing group covers, the ones most providers serve first.
 */
export const buildModelSuggestions = (
  served: readonly { provider: string; models: readonly string[] }[],
  groups: readonly ModelGroup[],
  limit = 12
): ModelSuggestion[] => {
  const patterns = groups.flatMap(groupPatterns);
  // Adding a group replaces one with the same name, so never suggest an existing name.
  const names = new Set(groups.map((group) => group.name.trim().toLowerCase()));
  const byName = new Map<string, ModelSuggestion>();
  for (const { provider, models } of served) {
    for (const model of models) {
      const name = normalizeModelId(model);
      if (!name || names.has(name) || patterns.some((pattern) => matchesPattern(pattern, name))) continue;
      const entry = byName.get(name) ?? { name, providers: [] };
      if (!entry.providers.includes(provider)) entry.providers.push(provider);
      byName.set(name, entry);
    }
  }
  return [...byName.values()]
    .sort((a, b) => b.providers.length - a.providers.length || a.name.localeCompare(b.name))
    .slice(0, limit);
};

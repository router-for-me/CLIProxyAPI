import type { PluginConfigField, PluginConfigObject } from '@/types';
import { isRecord } from '@/utils/helpers';

/** Form values: booleans stay booleans, everything else is edited as text. */
export type DraftValue = string | boolean;

/** The plugin's own config fields plus the `priority` every instance has. */
export const PRIORITY_FIELD: PluginConfigField = {
  name: 'priority',
  type: 'integer',
  enumValues: [],
  description: 'Higher runs first when several plugins handle the same hook.',
};

const fieldType = (field: PluginConfigField) => field.type.trim().toLowerCase();
export const isBooleanField = (field: PluginConfigField) => fieldType(field) === 'boolean';
export const isJsonField = (field: PluginConfigField) => ['array', 'object'].includes(fieldType(field));
export const isEnumField = (field: PluginConfigField) =>
  fieldType(field) === 'enum' && field.enumValues.length > 0;

export function toDraftValue(field: PluginConfigField, value: unknown): DraftValue {
  if (isBooleanField(field)) return value === true;
  if (value === undefined || value === null) return field === PRIORITY_FIELD ? '0' : '';
  if (isJsonField(field)) return JSON.stringify(value, null, 2);
  return String(value);
}

/**
 * Turns the touched form values into a config patch. A cleared field becomes
 * null, which `pluginsApi.patchConfig` removes from the stored object.
 */
export function buildPatch(
  fields: PluginConfigField[],
  values: Record<string, DraftValue>,
  touched: Set<string>,
): { patch: PluginConfigObject; errors: Record<string, string> } {
  const patch: PluginConfigObject = {};
  const errors: Record<string, string> = {};
  for (const field of fields) {
    if (!touched.has(field.name)) continue;
    const value = values[field.name];
    const type = fieldType(field);
    if (typeof value === 'boolean') {
      patch[field.name] = value;
      continue;
    }
    const text = value.trim();
    if (!text) {
      patch[field.name] = field === PRIORITY_FIELD ? 0 : null;
    } else if (type === 'integer') {
      if (/^-?\d+$/.test(text)) patch[field.name] = Number.parseInt(text, 10);
      else errors[field.name] = 'Enter a whole number';
    } else if (type === 'number') {
      if (Number.isFinite(Number(text))) patch[field.name] = Number(text);
      else errors[field.name] = 'Enter a number';
    } else if (isEnumField(field) && !field.enumValues.includes(text)) {
      errors[field.name] = `Choose one of ${field.enumValues.join(', ')}`;
    } else if (isJsonField(field)) {
      try {
        const parsed: unknown = JSON.parse(text);
        if (type === 'array' ? Array.isArray(parsed) : isRecord(parsed)) patch[field.name] = parsed;
        else errors[field.name] = `Expected a JSON ${type}`;
      } catch {
        errors[field.name] = 'Invalid JSON';
      }
    } else {
      patch[field.name] = text;
    }
  }
  return { patch, errors };
}

import { useEffect, useState } from 'react';
import { pluginsApi } from '@/services/api';
import type { PluginListEntry } from '@/types';
import { Button, Input, Modal, Spinner, Switch, cx } from '~/components/ui';
import { notify } from '~/components/Toasts';
import { errorMessage } from '~/lib/resource';
import {
  PRIORITY_FIELD,
  buildPatch,
  isBooleanField,
  isEnumField,
  isJsonField,
  toDraftValue,
  type DraftValue,
} from './configDraft';
import { pluginTitle } from './model';
import s from './Plugins.module.css';

type Load = { kind: 'loading' } | { kind: 'ready' } | { kind: 'error'; message: string };

export function ConfigModal({
  plugin,
  onClose,
  onSaved,
}: {
  plugin: PluginListEntry;
  onClose: () => void;
  onSaved: () => void;
}) {
  const fields = [PRIORITY_FIELD, ...plugin.configFields];
  const [load, setLoad] = useState<Load>({ kind: 'loading' });
  const [values, setValues] = useState<Record<string, DraftValue>>({});
  const [touched, setTouched] = useState(() => new Set<string>());
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    let live = true;
    pluginsApi
      .getConfig(plugin.id)
      .then((config) => {
        if (!live) return;
        setValues(Object.fromEntries(fields.map((f) => [f.name, toDraftValue(f, config[f.name])])));
        setLoad({ kind: 'ready' });
      })
      .catch((error: unknown) => live && setLoad({ kind: 'error', message: errorMessage(error) }));
    return () => {
      live = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [plugin.id]);

  const set = (name: string, value: DraftValue) => {
    setValues((v) => ({ ...v, [name]: value }));
    setTouched((t) => new Set(t).add(name));
    setErrors(({ [name]: _, ...rest }) => rest);
  };

  const save = async () => {
    const { patch, errors: invalid } = buildPatch(fields, values, touched);
    if (Object.keys(invalid).length > 0) return setErrors(invalid);
    if (Object.keys(patch).length === 0) return onClose();
    setSaving(true);
    try {
      await pluginsApi.patchConfig(plugin.id, patch);
      notify(`Saved ${pluginTitle(plugin)} config`, 'success');
      onSaved();
      onClose();
    } catch (error) {
      notify(`Could not save config: ${errorMessage(error)}`, 'error');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal
      title={`Configure ${pluginTitle(plugin)}`}
      onClose={onClose}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={save} disabled={load.kind !== 'ready' || saving}>
            {saving ? 'Saving…' : 'Save'}
          </Button>
        </>
      }
    >
      {load.kind === 'loading' && (
        <div className={s.placeholder}>
          <Spinner /> Loading config
        </div>
      )}
      {load.kind === 'error' && <div className={s.errorBar}>{load.message}</div>}
      {load.kind === 'ready' && (
        <div className={s.form}>
          {fields.map((field) => {
            const value = values[field.name];
            const id = `plugin-field-${field.name}`;
            return (
              <div key={field.name} className={cx(s.field, isBooleanField(field) && s.fieldInline)}>
                <label htmlFor={id} className={s.fieldLabel}>
                  {field.name}
                  {field.description && <span className={s.fieldHint}>{field.description}</span>}
                </label>
                {isBooleanField(field) ? (
                  <Switch checked={value === true} onChange={(v) => set(field.name, v)} label={field.name} />
                ) : isEnumField(field) ? (
                  <select
                    id={id}
                    className={s.select}
                    value={String(value)}
                    onChange={(e) => set(field.name, e.target.value)}
                  >
                    <option value="">Not set</option>
                    {field.enumValues.map((option) => (
                      <option key={option}>{option}</option>
                    ))}
                  </select>
                ) : isJsonField(field) ? (
                  <textarea
                    id={id}
                    className={s.textarea}
                    spellCheck={false}
                    rows={4}
                    value={String(value)}
                    onChange={(e) => set(field.name, e.target.value)}
                  />
                ) : (
                  <Input id={id} value={String(value)} onChange={(e) => set(field.name, e.target.value)} />
                )}
                {errors[field.name] && <span className={s.fieldError}>{errors[field.name]}</span>}
              </div>
            );
          })}
        </div>
      )}
    </Modal>
  );
}

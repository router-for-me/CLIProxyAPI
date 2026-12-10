import { useRef, useState, type ReactNode } from 'react';
import { Icon } from '~/components/Icon';
import { ProviderIcon } from '~/components/providers';
import { notify } from '~/components/Toasts';
import { Button, IconButton, Input, Modal, Spinner, Switch, cx } from '~/components/ui';
import { errorMessage } from '~/lib/resource';
import {
  FAMILIES,
  draftFromRow,
  emptyDraft,
  familyInfo,
  keyOptional,
  saveDraft,
  validate,
  type Draft,
  type Family,
  type Row,
} from './model';
import s from './ProvidersPage.module.css';

export function ProviderForm({
  row,
  initialFamily,
  onClose,
  onSaved,
}: {
  row?: Row;
  initialFamily: Family;
  onClose: () => void;
  onSaved: () => void;
}) {
  const [draft, setDraft] = useState<Draft>(() => (row ? draftFromRow(row) : emptyDraft(initialFamily)));
  const [saving, setSaving] = useState(false);
  // Enter and the Save button can both fire before a re-render shows `saving`; one save at a time.
  const savingRef = useRef(false);
  const [error, setError] = useState<string | null>(null);
  const [showKeys, setShowKeys] = useState(false);
  const info = familyInfo(draft.family);
  const isOpenAI = draft.family === 'openai-compatibility';
  const patch = (next: Partial<Draft>) => setDraft((d) => ({ ...d, ...next }));

  const submit = async () => {
    if (savingRef.current) return;
    const problem = validate(draft);
    if (problem) return setError(problem);
    setError(null);
    savingRef.current = true;
    setSaving(true);
    try {
      await saveDraft(draft, row);
      notify(row ? 'Provider saved' : 'Provider added', 'success');
      onSaved();
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      savingRef.current = false;
      setSaving(false);
    }
  };

  const keyType = showKeys ? 'text' : 'password';
  const revealKeys = (
    <IconButton
      icon={showKeys ? 'eyeOff' : 'eye'}
      label={showKeys ? 'Hide keys' : 'Show keys'}
      className={s.inlineIcon}
      onClick={() => setShowKeys((v) => !v)}
    />
  );

  return (
    <Modal
      wide
      title={
        <span className={s.modalTitle}>
          <ProviderIcon type={info.icon} size={18} />
          {row ? `Edit ${info.label} provider` : 'Add provider'}
        </span>
      }
      // Closing mid-save would let the old save close whichever editor opens next.
      onClose={saving ? () => undefined : onClose}
      footer={
        <>
          {error && <span className={s.formError}>{error}</span>}
          <Button variant="ghost" disabled={saving} onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={() => void submit()} disabled={saving}>
            {saving && <Spinner />}
            {row ? 'Save' : 'Add provider'}
          </Button>
        </>
      }
    >
      <form
        className={s.form}
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        {!row && (
          <div className={s.field}>
            <span className={s.label}>Type</span>
            <div className={s.typePicker} role="radiogroup">
              {FAMILIES.map((f) => (
                <button
                  key={f.id}
                  type="button"
                  role="radio"
                  aria-checked={draft.family === f.id}
                  className={cx(s.tab, draft.family === f.id && s.tabActive)}
                  onClick={() => patch({ family: f.id })}
                >
                  <ProviderIcon type={f.icon} size={16} />
                  {f.label}
                </button>
              ))}
            </div>
          </div>
        )}

        <div className={s.grid}>
          {isOpenAI ? (
            <Field label="Name" required>
              <Input value={draft.name} placeholder="openrouter" onChange={(e) => patch({ name: e.target.value })} />
            </Field>
          ) : (
            <Field label="API key" required={!keyOptional(draft.family)}
              hint={keyOptional(draft.family) ? 'Optional when the base URL needs no key.' : undefined}>
              <div className={s.withIcon}>
                <Input
                  type={keyType}
                  autoComplete="off"
                  value={draft.apiKey}
                  placeholder="sk-…"
                  className={s.mono}
                  onChange={(e) => patch({ apiKey: e.target.value })}
                />
                {revealKeys}
              </div>
            </Field>
          )}
          <Field label="Base URL" required={info.baseUrlRequired}>
            <Input
              value={draft.baseUrl}
              placeholder={isOpenAI ? 'https://api.example.com/v1' : 'Default endpoint'}
              onChange={(e) => patch({ baseUrl: e.target.value })}
            />
          </Field>
          {!isOpenAI && (
            <Field label="Proxy URL">
              <Input
                value={draft.proxyUrl}
                placeholder="socks5://127.0.0.1:1080"
                onChange={(e) => patch({ proxyUrl: e.target.value })}
              />
            </Field>
          )}
          <Field label="Model prefix" hint="Clients call prefix/model to route here.">
            <Input value={draft.prefix} placeholder="None" onChange={(e) => patch({ prefix: e.target.value })} />
          </Field>
        </div>

        {isOpenAI && (
          <ListSection
            title="API keys"
            action={revealKeys}
            addLabel="Add key"
            onAdd={() => patch({ keys: [...draft.keys, { apiKey: '' }] })}
          >
            {draft.keys.map((entry, i) => (
              <div key={i} className={s.listRow}>
                <Input
                  type={keyType}
                  autoComplete="off"
                  className={s.mono}
                  value={entry.apiKey}
                  placeholder="API key"
                  onChange={(e) =>
                    patch({ keys: draft.keys.map((k, j) => (j === i ? { ...k, apiKey: e.target.value } : k)) })
                  }
                />
                <Input
                  value={entry.proxyUrl ?? ''}
                  placeholder="Proxy URL (optional)"
                  onChange={(e) =>
                    patch({ keys: draft.keys.map((k, j) => (j === i ? { ...k, proxyUrl: e.target.value } : k)) })
                  }
                />
                <IconButton
                  icon="x"
                  label="Remove key"
                  className={s.inlineIcon}
                  onClick={() => patch({ keys: draft.keys.filter((_, j) => j !== i) })}
                />
              </div>
            ))}
          </ListSection>
        )}

        <ListSection
          title="Models"
          hint="Upstream model on the left, the name clients use on the right. Leave the alias empty to keep the name."
          addLabel="Add model"
          onAdd={() => patch({ models: [...draft.models, { name: '', alias: '', sourceIndex: null }] })}
        >
          {draft.models.map((model, i) => (
            <div key={model.sourceIndex ?? `new-${i}`} className={s.listRow}>
              <Input
                value={model.name}
                placeholder="Upstream model"
                onChange={(e) =>
                  patch({ models: draft.models.map((m, j) => (j === i ? { ...m, name: e.target.value } : m)) })
                }
              />
              <Icon name="chevronRight" size={14} className={s.arrow} />
              <Input
                value={model.alias ?? ''}
                placeholder="Alias"
                onChange={(e) =>
                  patch({ models: draft.models.map((m, j) => (j === i ? { ...m, alias: e.target.value } : m)) })
                }
              />
              <IconButton
                icon="x"
                label="Remove model"
                className={s.inlineIcon}
                onClick={() => patch({ models: draft.models.filter((_, j) => j !== i) })}
              />
            </div>
          ))}
        </ListSection>

        <ListSection
          title="Headers"
          addLabel="Add header"
          onAdd={() => patch({ headers: [...draft.headers, { key: '', value: '' }] })}
        >
          {draft.headers.map((header, i) => (
            <div key={i} className={s.listRow}>
              <Input
                value={header.key}
                placeholder="Header"
                onChange={(e) =>
                  patch({ headers: draft.headers.map((h, j) => (j === i ? { ...h, key: e.target.value } : h)) })
                }
              />
              <Input
                value={header.value}
                placeholder="Value"
                onChange={(e) =>
                  patch({ headers: draft.headers.map((h, j) => (j === i ? { ...h, value: e.target.value } : h)) })
                }
              />
              <IconButton
                icon="x"
                label="Remove header"
                className={s.inlineIcon}
                onClick={() => patch({ headers: draft.headers.filter((_, j) => j !== i) })}
              />
            </div>
          ))}
        </ListSection>

        {!isOpenAI && (
          <Field label="Excluded models" hint="One per line or comma separated. Wildcards like gemini-2.5-* work.">
            <textarea
              className={s.textarea}
              rows={3}
              value={draft.excluded}
              onChange={(e) => patch({ excluded: e.target.value })}
            />
          </Field>
        )}

        <div className={s.enabledRow}>
          <div>
            <div className={s.label}>Enabled</div>
            <div className={s.hint}>Disabled providers stay in the config but receive no requests.</div>
          </div>
          <Switch label="Enabled" checked={draft.enabled} onChange={(enabled) => patch({ enabled })} />
        </div>
        <button type="submit" hidden disabled={saving} />
      </form>
    </Modal>
  );
}

function Field({
  label,
  hint,
  required,
  children,
}: {
  label: string;
  hint?: string;
  required?: boolean;
  children: ReactNode;
}) {
  return (
    <label className={s.field}>
      <span className={s.label}>
        {label}
        {required && <span className={s.required}> *</span>}
      </span>
      {children}
      {hint && <span className={s.hint}>{hint}</span>}
    </label>
  );
}

function ListSection({
  title,
  hint,
  action,
  addLabel,
  onAdd,
  children,
}: {
  title: string;
  hint?: string;
  action?: ReactNode;
  addLabel: string;
  onAdd: () => void;
  children: ReactNode;
}) {
  return (
    <div className={s.listSection}>
      <div className={s.listHead}>
        <span className={s.label}>{title}</span>
        <span className={s.listActions}>
          {action}
          <Button size="sm" variant="ghost" icon="plus" onClick={onAdd}>
            {addLabel}
          </Button>
        </span>
      </div>
      {hint && <div className={s.hint}>{hint}</div>}
      <div className={s.list}>{children}</div>
    </div>
  );
}

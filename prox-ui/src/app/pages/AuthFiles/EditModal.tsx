import { useState } from 'react';
import { authFilesApi, type AuthFileFieldsPatch } from '@/services/api/authFiles';
import type { AuthFileItem } from '@/types';
import {
  MAX_CREDENTIAL_WEIGHT,
  parseCredentialWeightText,
  readCredentialWeight,
  validateCredentialWeightText,
} from '@/utils/credentialWeight';
import { notify } from '~/components/Toasts';
import { Button, Input, Modal, Segmented, Spinner } from '~/components/ui';
import { PRIORITY_TIERS, PRIORITY_TIER_HELP, resolvePriorityTier, type PriorityTierId } from '~/features/authFiles/priorityTier';
import { errorMessage } from '~/lib/resource';
import { credentialId, noteOf } from './model';
import s from './AuthFilesPage.module.css';

const INTEGER = /^[+-]?\d+$/;

/** The tier a typed priority maps to; empty is the normal tier, other numbers are custom. */
const tierOf = (text: string): PriorityTierId | 'custom' => {
  if (text !== '' && !INTEGER.test(text)) return 'custom';
  const tier = resolvePriorityTier(text === '' ? undefined : Number.parseInt(text, 10));
  return tier.kind === 'tier' ? tier.id : 'custom';
};

/**
 * Edits the note, routing priority and weight through PATCH /credentials/fields.
 * That endpoint takes no auth_index; its `name` is matched against the credential id
 * first, so sending the id targets this exact credential.
 */
export function EditModal({
  file,
  title,
  onClose,
  onSaved,
}: {
  file: AuthFileItem;
  title: string;
  onClose: () => void;
  onSaved: () => void;
}) {
  const initialNote = noteOf(file);
  const initialPriority = Number.isSafeInteger(file.priority) ? String(file.priority) : '';
  const originalWeight = readCredentialWeight(file.weight);
  const initialWeight = originalWeight === undefined ? '' : String(originalWeight);
  const [note, setNote] = useState(initialNote);
  const [priority, setPriority] = useState(initialPriority);
  const [weight, setWeight] = useState(initialWeight);
  const [saving, setSaving] = useState(false);

  const priorityText = priority.trim();
  const priorityInvalid = priorityText !== '' && !INTEGER.test(priorityText);
  const weightError = validateCredentialWeightText(weight);
  const nextWeight = parseCredentialWeightText(weight);
  const dirty = note.trim() !== initialNote || priorityText !== initialPriority || nextWeight !== originalWeight;

  const save = async () => {
    // The backend treats priority 0 as "unset" and an empty note as "remove".
    const patch: AuthFileFieldsPatch = {};
    if (note.trim() !== initialNote) patch.note = note.trim();
    if (priorityText !== initialPriority) patch.priority = priorityText ? Number.parseInt(priorityText, 10) : 0;
    // An empty weight clears the field (null) so the backend falls back to 1.
    if (nextWeight !== originalWeight) patch.weight = nextWeight ?? null;
    setSaving(true);
    try {
      await authFilesApi.patchFields(credentialId(file), patch);
      notify('Saved', 'success');
      onSaved();
      onClose();
    } catch (error) {
      notify(`Could not save: ${errorMessage(error)}`, 'error');
      setSaving(false);
    }
  };

  return (
    <Modal
      title="Edit credential"
      // Closing mid-save would let the old save close whichever editor opens next.
      onClose={saving ? () => undefined : onClose}
      footer={
        <>
          <Button variant="ghost" disabled={saving} onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" disabled={!dirty || priorityInvalid || weightError !== null || saving} onClick={save}>
            {saving && <Spinner />}
            Save
          </Button>
        </>
      }
    >
      <div className={s.form}>
        <div className={s.formSubject}>{title}</div>
        <label className={s.field}>
          <span className={s.fieldLabel}>Note</span>
          <Input value={note} placeholder="Shown instead of the account" onChange={(e) => setNote(e.target.value)} />
        </label>
        <label className={s.field}>
          <span className={s.fieldLabel}>Priority</span>
          <Segmented<PriorityTierId | 'custom'>
            options={PRIORITY_TIERS.map((tier) => ({ value: tier.id, label: tier.label }))}
            value={tierOf(priorityText)}
            onChange={(id) => {
              const tier = PRIORITY_TIERS.find((entry) => entry.id === id);
              if (tier) setPriority(String(tier.value));
            }}
          />
          <Input
            value={priority}
            inputMode="numeric"
            placeholder="Default"
            onChange={(e) => setPriority(e.target.value)}
          />
          <span className={priorityInvalid ? s.fieldError : s.fieldHint}>
            {priorityInvalid ? 'Priority must be a whole number.' : PRIORITY_TIER_HELP}
          </span>
        </label>
        <label className={s.field}>
          <span className={s.fieldLabel}>Weight</span>
          <Input value={weight} inputMode="numeric" placeholder="1" onChange={(e) => setWeight(e.target.value)} />
          <span className={weightError ? s.fieldError : s.fieldHint}>
            {weightError === 'max'
              ? `Weight cannot exceed ${MAX_CREDENTIAL_WEIGHT.toLocaleString()}.`
              : weightError
                ? 'Weight must be a whole number.'
                : 'Only used by weighted round robin. Empty counts as 1; 0 or less takes no share.'}
          </span>
        </label>
      </div>
    </Modal>
  );
}

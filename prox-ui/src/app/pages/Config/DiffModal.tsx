import { useMemo } from 'react';
import { Icon } from '~/components/Icon';
import { Button, Modal, Spinner, cx } from '~/components/ui';
import type { DiffLine } from './diff';
import { diffMasker } from './secrets';
import type { Preview } from './useConfigDocument';
import s from './ConfigPage.module.css';

const SIGN = { same: ' ', add: '+', del: '-' } as const;

/** Hidden secrets are replaced, not blurred, so they never reach the DOM. */
function useMask(preview: Preview, showSecrets: boolean) {
  return useMemo(
    () => (showSecrets ? (line: DiffLine) => line.text : diffMasker(preview.before, preview.after)),
    [preview, showSecrets]
  );
}

export function DiffModal({
  preview,
  busy,
  showSecrets,
  onClose,
  onConfirm,
}: {
  preview: Preview;
  busy: boolean;
  showSecrets: boolean;
  onClose: () => void;
  onConfirm: () => void;
}) {
  const { diff } = preview;
  const mask = useMask(preview, showSecrets);
  return (
    <Modal
      wide
      title={
        <span className={s.diffTitle}>
          Review changes
          <span className={s.diffStats}>
            <span className={s.added}>+{diff.added}</span>
            <span className={s.removed}>−{diff.removed}</span>
          </span>
        </span>
      }
      onClose={busy ? () => {} : onClose}
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button variant="primary" onClick={onConfirm} disabled={busy}>
            {busy && <Spinner />}
            {busy ? 'Saving…' : 'Save changes'}
          </Button>
        </>
      }
    >
      <p className={s.diffNote}>
        {preview.view === 'yaml'
          ? 'Replaces config.yaml on the server. The write is rejected if the file changes again before it lands.'
          : 'Only the changed fields are sent. The preview shows how config.yaml will read afterwards.'}
      </p>
      {preview.serverChanged && (
        <div className={s.callout}>
          <Icon name="alert" size={15} />
          {preview.view === 'yaml'
            ? 'config.yaml changed on the server since you opened it. Saving overwrites those changes with your copy.'
            : 'config.yaml changed on the server since you opened it. Your fields are applied on top of the latest file.'}
        </div>
      )}
      <div className={s.diff}>
        {diff.hunks.map((hunk, index) => (
          <div key={index} className={s.hunk}>
            {hunk.lines.map((line, i) => (
              <div key={i} className={cx(s.diffLine, s[`line_${line.kind}`])}>
                <span className={s.lineNo}>{line.oldNo ?? ''}</span>
                <span className={s.lineNo}>{line.newNo ?? ''}</span>
                <span className={s.sign}>{SIGN[line.kind]}</span>
                <span className={s.lineText}>{mask(line) || ' '}</span>
              </div>
            ))}
          </div>
        ))}
      </div>
    </Modal>
  );
}

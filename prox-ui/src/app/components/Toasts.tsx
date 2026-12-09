import { useEffect } from 'react';
import { useNotificationStore } from '@/stores';
import { Button, Modal } from './ui';
import s from './Toasts.module.css';

/** Renders the vendored notification + confirmation stores. */
export function Toasts() {
  const notifications = useNotificationStore((st) => st.notifications);
  const remove = useNotificationStore((st) => st.removeNotification);
  const confirmation = useNotificationStore((st) => st.confirmation);
  const hide = useNotificationStore((st) => st.hideConfirmation);
  const setLoading = useNotificationStore((st) => st.setConfirmationLoading);

  useEffect(() => {
    const timers = notifications.map((n) => window.setTimeout(() => remove(n.id), n.duration ?? 3500));
    return () => timers.forEach(clearTimeout);
  }, [notifications, remove]);

  const options = confirmation.options;
  return (
    <>
      <div className={s.stack} aria-live="polite">
        {notifications.map((n) => (
          <div key={n.id} className={`${s.toast} ${s[n.type] ?? ''}`} onClick={() => remove(n.id)}>
            <span className={s.dot} />
            {n.message}
          </div>
        ))}
      </div>
      {confirmation.isOpen && options && (
        <Modal
          title={options.title ?? 'Are you sure?'}
          onClose={() => {
            options.onCancel?.();
            hide();
          }}
          footer={
            <>
              <Button
                variant="ghost"
                onClick={() => {
                  options.onCancel?.();
                  hide();
                }}
              >
                {options.cancelText ?? 'Cancel'}
              </Button>
              <Button
                variant={options.variant === 'danger' ? 'danger' : 'primary'}
                disabled={confirmation.isLoading}
                onClick={async () => {
                  setLoading(true);
                  try {
                    await options.onConfirm();
                  } finally {
                    hide();
                  }
                }}
              >
                {options.confirmText ?? 'Confirm'}
              </Button>
            </>
          }
        >
          <div style={{ color: 'var(--text-2)' }}>{options.message}</div>
        </Modal>
      )}
    </>
  );
}

export const notify = (message: string, type: 'success' | 'error' | 'info' | 'warning' = 'info') =>
  useNotificationStore.getState().showNotification(message, type);

export const confirm = (options: {
  title: string;
  message: string;
  confirmText?: string;
  danger?: boolean;
  onConfirm: () => void | Promise<void>;
}) =>
  useNotificationStore.getState().showConfirmation({
    ...options,
    variant: options.danger ? 'danger' : 'primary',
  });

import { useEffect, useState } from 'react';
import { LogPreviewTooLargeError, logsApi, type ErrorLogFile } from '@/services/api';
import { useConfigStore } from '@/stores';
import { Button, Empty, Modal, Spinner } from '~/components/ui';
import { notify } from '~/components/Toasts';
import { createResource, errorMessage } from '~/lib/resource';
import { fmtBytes, fmtDateTime, fmtRelative } from '~/lib/format';
import s from './Logs.module.css';

export const useErrorLogs = createResource(async () =>
  (await logsApi.fetchErrorLogs()).files.sort((a, b) => (b.modified ?? 0) - (a.modified ?? 0)),
);

type Preview = { kind: 'loading' } | { kind: 'ready'; text: string } | { kind: 'error'; message: string };

async function download(name: string) {
  try {
    const response = await logsApi.downloadErrorLog(name);
    const url = URL.createObjectURL(new Blob([response.data], { type: 'text/plain' }));
    const a = Object.assign(document.createElement('a'), {
      href: url,
      download: name,
    });
    a.click();
    URL.revokeObjectURL(url);
  } catch (error) {
    notify(`Download failed: ${errorMessage(error)}`, 'error');
  }
}

export function ErrorLogs() {
  const { data, error, loading, refresh } = useErrorLogs();
  const requestLog = useConfigStore((st) => st.config?.requestLog ?? false);
  const [open, setOpen] = useState<ErrorLogFile | null>(null);

  return (
    <section className={s.listCard}>
      {requestLog && (
        <div className={s.notice}>
          Request logging is on, so failed requests go to full request logs and this list stays empty.
        </div>
      )}
      {error && (
        <div className={s.errorBar}>
          <span>{error}</span>
          <button type="button" className={s.linkButton} onClick={() => void refresh()}>
            Retry
          </button>
        </div>
      )}
      {data === null ? (
        loading && (
          <div className={s.placeholder}>
            <Spinner /> Loading error logs
          </div>
        )
      ) : data.length === 0 ? (
        <Empty title="No request error logs">
          Failed requests are saved here while request logging is off.
        </Empty>
      ) : (
        <table className={s.table}>
          <thead>
            <tr>
              <th>File</th>
              <th className={s.num}>Size</th>
              <th>Modified</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {data.map((file) => (
              <tr key={file.name}>
                <td>
                  <button type="button" className={s.fileName} onClick={() => setOpen(file)}>
                    {file.name}
                  </button>
                </td>
                <td className={s.num}>{file.size === undefined ? '—' : fmtBytes(file.size)}</td>
                <td title={file.modified ? fmtDateTime(file.modified * 1000) : undefined}>
                  {file.modified ? fmtRelative(file.modified * 1000) : '—'}
                </td>
                <td className={s.rowActions}>
                  <button type="button" className={s.linkButton} onClick={() => setOpen(file)}>
                    Open
                  </button>
                  <button type="button" className={s.linkButton} onClick={() => void download(file.name)}>
                    Download
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {open && <ErrorLogModal file={open} onClose={() => setOpen(null)} />}
    </section>
  );
}

function ErrorLogModal({ file, onClose }: { file: ErrorLogFile; onClose: () => void }) {
  const [preview, setPreview] = useState<Preview>({ kind: 'loading' });

  useEffect(() => {
    const controller = new AbortController();
    logsApi
      .previewLog(file, undefined, controller.signal)
      .then((text) => setPreview({ kind: 'ready', text }))
      .catch((error: unknown) => {
        if (controller.signal.aborted) return;
        setPreview({
          kind: 'error',
          message:
            error instanceof LogPreviewTooLargeError
              ? 'This file is too large to preview. Download it instead.'
              : errorMessage(error),
        });
      });
    return () => controller.abort();
  }, [file]);

  const copy = async () => {
    if (preview.kind !== 'ready') return;
    try {
      await navigator.clipboard.writeText(preview.text);
      notify('Copied to clipboard', 'success');
    } catch {
      notify('Copy failed', 'error');
    }
  };

  return (
    <Modal
      wide
      title={<span className={s.modalTitle}>{file.name}</span>}
      onClose={onClose}
      footer={
        <>
          <Button variant="ghost" icon="copy" onClick={copy} disabled={preview.kind !== 'ready'}>
            Copy
          </Button>
          <Button variant="primary" icon="download" onClick={() => void download(file.name)}>
            Download
          </Button>
        </>
      }
    >
      <div className={s.modalMeta}>
        {file.size !== undefined && <span>{fmtBytes(file.size)}</span>}
        {file.modified && <span>{fmtDateTime(file.modified * 1000)}</span>}
      </div>
      {preview.kind === 'loading' && (
        <div className={s.placeholder}>
          <Spinner /> Loading
        </div>
      )}
      {preview.kind === 'error' && <div className={s.errorBar}>{preview.message}</div>}
      {preview.kind === 'ready' &&
        (preview.text ? (
          <pre className={s.preview}>{preview.text}</pre>
        ) : (
          <div className={s.placeholder}>This file is empty.</div>
        ))}
    </Modal>
  );
}

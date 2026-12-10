import { useRef, useState, type DragEvent } from 'react';
import { vertexApi } from '@/services/api';
import { getErrorMessage } from '@/utils/helpers';
import { Button, Input, Modal, cx } from '~/components/ui';
import { Icon } from '~/components/Icon';
import { notify } from '~/components/Toasts';
import { Alert, FlowTitle, SuccessView } from './FlowParts';
import s from './Flow.module.css';

interface ImportResult {
  projectId?: string;
  email?: string;
  location?: string;
  authFile?: string;
}

const DEFAULT_REGION = 'global';

/** Vertex AI: upload a Google Cloud service-account key JSON (`POST /oauth/import?provider=vertex`). */
export function VertexModal({
  onClose,
  onImported,
  onViewCredentials,
}: {
  onClose: () => void;
  onImported: () => void;
  onViewCredentials: () => void;
}) {
  const fileInput = useRef<HTMLInputElement>(null);
  const [file, setFile] = useState<File>();
  const [location, setLocation] = useState('');
  const [dragging, setDragging] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [result, setResult] = useState<ImportResult>();

  const pick = (next: File | undefined) => {
    if (!next) return;
    if (!next.name.toLowerCase().endsWith('.json')) {
      setFile(undefined);
      setError('Choose a .json service account key file.');
      return;
    }
    setFile(next);
    setError('');
  };

  const onDrop = (event: DragEvent<HTMLButtonElement>) => {
    event.preventDefault();
    setDragging(false);
    pick(event.dataTransfer.files?.[0]);
  };

  const importCredential = async () => {
    if (!file || loading) return;
    setLoading(true);
    setError('');
    try {
      // The upload endpoint falls back to us-central1, unlike the CLI importer and the
      // Vertex executor, which use global. Send the default so the hint below is true.
      const res = await vertexApi.importCredential(file, location.trim() || DEFAULT_REGION);
      setResult({
        projectId: res.project_id,
        email: res.email,
        location: res.location,
        authFile: res['auth-file'] ?? res.auth_file,
      });
      notify('Vertex credential imported', 'success');
      onImported();
    } catch (err) {
      setError(getErrorMessage(err, 'Upload failed'));
    } finally {
      setLoading(false);
    }
  };

  const facts = result
    ? [
        ['Project', result.projectId],
        ['Service account', result.email],
        ['Region', result.location],
        ['Saved as', result.authFile],
      ].filter((row): row is [string, string] => Boolean(row[1]))
    : [];

  return (
    <Modal
      title={<FlowTitle icon={{ type: 'vertex' }} title="Import Vertex AI credential" caption="Service account key JSON" />}
      onClose={onClose}
    >
      {result ? (
        <SuccessView
          title="Credential saved"
          hint={
            facts.length > 0 && (
              <dl className={s.facts}>
                {facts.map(([label, value]) => (
                  <div key={label} className={s.fact}>
                    <dt>{label}</dt>
                    <dd>{value}</dd>
                  </div>
                ))}
              </dl>
            )
          }
        >
          <Button onClick={onViewCredentials}>View auth files</Button>
          <Button
            variant="primary"
            onClick={() => {
              setResult(undefined);
              setFile(undefined);
            }}
          >
            Import another
          </Button>
        </SuccessView>
      ) : (
        <div className={s.stack}>
          <div className={s.field}>
            <span className={s.label}>Service account key</span>
            <button
              type="button"
              className={cx(s.drop, dragging && s.dropActive)}
              onClick={() => fileInput.current?.click()}
              onDragOver={(event) => {
                event.preventDefault();
                setDragging(true);
              }}
              onDragLeave={() => setDragging(false)}
              onDrop={onDrop}
            >
              <Icon name="upload" size={16} />
              {file ? (
                <span className={s.dropFile}>{file.name}</span>
              ) : (
                <span>Choose or drop a JSON file</span>
              )}
              {file && <span className={s.dropHint}>Replace</span>}
            </button>
            <input
              ref={fileInput}
              type="file"
              accept=".json,application/json"
              hidden
              onChange={(event) => {
                pick(event.target.files?.[0]);
                event.target.value = '';
              }}
            />
            <span className={s.hint}>Only Google Cloud service account key files are accepted.</span>
          </div>
          <label className={s.field}>
            <span className={s.label}>Region</span>
            <Input
              value={location}
              onChange={(event) => setLocation(event.target.value)}
              placeholder={DEFAULT_REGION}
              spellCheck={false}
            />
            <span className={s.hint}>Leave empty to use the default region, {DEFAULT_REGION}.</span>
          </label>
          {error && <Alert>{error}</Alert>}
          <div>
            <Button variant="primary" disabled={!file || loading} onClick={() => void importCredential()}>
              {loading ? 'Importing…' : 'Import credential'}
            </Button>
          </div>
        </div>
      )}
    </Modal>
  );
}

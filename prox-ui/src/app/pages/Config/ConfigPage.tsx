import { useState } from 'react';
import { Icon } from '~/components/Icon';
import { confirm } from '~/components/Toasts';
import { Button, Empty, PageHeader, SearchInput, Segmented, Spinner, cx } from '~/components/ui';
import { DiffModal } from './DiffModal';
import { SettingsView } from './SettingsView';
import { YamlEditor } from './YamlEditor';
import { useConfigDocument, type View } from './useConfigDocument';
import s from './ConfigPage.module.css';

export function ConfigPage() {
  const [view, setView] = useState<View>('settings');
  const [query, setQuery] = useState('');
  const [showSecrets, setShowSecrets] = useState(false);
  const doc = useConfigDocument(view);
  const { base } = doc;

  const switchView = (next: View) => {
    if (next === view) return;
    if (!doc.dirty) return setView(next);
    confirm({
      title: 'Discard unsaved changes?',
      message: `Your ${view === 'yaml' ? 'YAML' : 'settings'} edits have not been saved.`,
      confirmText: 'Discard',
      danger: true,
      onConfirm: () => {
        doc.discard();
        setView(next);
      },
    });
  };

  const reload = () => {
    if (!doc.yamlDirty && !doc.settingsDirty) return void doc.reload();
    confirm({
      title: 'Reload config.yaml?',
      message: 'Reloading replaces your unsaved changes with the file on the server.',
      confirmText: 'Reload',
      danger: true,
      onConfirm: () => doc.reload(),
    });
  };

  const lines = base ? base.text.split('\n').length : 0;
  const noEtag = base !== null && !base.etag;
  const changeCount = Object.keys(doc.overrides).length;

  let body;
  if (doc.loading && !base) {
    body = (
      <div className={s.center}>
        <Spinner size={18} />
      </div>
    );
  } else if (!base) {
    body = (
      <Empty title="Could not load config.yaml">
        {doc.loadError}
        <div className={s.emptyAction}>
          <Button size="sm" icon="refresh" onClick={() => void doc.reload()}>
            Try again
          </Button>
        </div>
      </Empty>
    );
  } else if (view === 'settings') {
    body = doc.parseError ? (
      <Empty title="config.yaml has a syntax error">
        {doc.parseError}
        <div className={s.emptyAction}>
          <Button size="sm" onClick={() => switchView('yaml')}>
            Open YAML
          </Button>
        </div>
      </Empty>
    ) : (
      <SettingsView
        query={query}
        valueOf={doc.valueOf}
        modified={(id) => id in doc.overrides}
        onChange={doc.setSetting}
      />
    );
  } else {
    body = (
      <div className={s.editorWrap}>
        {noEtag && (
          <div className={s.callout}>
            <Icon name="alert" size={15} />
            Read-only. This server does not send an ETag for config.yaml, so a full-file save
            could overwrite concurrent changes. Use Settings, or edit the file on the host.
          </div>
        )}
        <div className={s.editor}>
          <YamlEditor
            value={doc.draft}
            onChange={doc.setDraft}
            readOnly={noEtag}
            showSecrets={showSecrets}
          />
        </div>
      </div>
    );
  }

  const showBar = base !== null && (view === 'yaml' ? !noEtag : doc.dirty);

  return (
    <div className={cx(s.page, view === 'yaml' && s.pageYaml)}>
      <PageHeader
        title="Config Panel"
        meta={
          base && (
            <>
              config.yaml <span className={s.dotSep}>·</span> {lines.toLocaleString()} lines
            </>
          )
        }
        actions={
          <Button icon="refresh" onClick={reload} disabled={doc.loading}>
            Reload
          </Button>
        }
      />

      <div className={s.controls}>
        <Segmented
          value={view}
          onChange={switchView}
          options={[
            { value: 'settings', label: 'Settings' },
            { value: 'yaml', label: 'YAML' },
          ]}
        />
        <div className={s.controlsEnd}>
          {view === 'settings' ? (
            <SearchInput value={query} onChange={setQuery} placeholder="Search settings" />
          ) : (
            <Button
              icon={showSecrets ? 'eyeOff' : 'eye'}
              onClick={() => setShowSecrets((v) => !v)}
            >
              {showSecrets ? 'Hide secrets' : 'Show secrets'}
            </Button>
          )}
        </div>
      </div>

      {body}

      {showBar && (
        <div className={cx(s.saveBar, view === 'settings' && s.saveBarSticky)}>
          <span className={s.saveStatus}>
            {doc.dirty && <span className={s.modified} />}
            {!doc.dirty
              ? 'No unsaved changes'
              : view === 'settings'
                ? `${changeCount} unsaved ${changeCount === 1 ? 'change' : 'changes'}`
                : 'Unsaved changes'}
          </span>
          <div className={s.saveActions}>
            <Button
              variant="ghost"
              disabled={!doc.dirty || doc.busy}
              onClick={() =>
                confirm({
                  title: 'Discard unsaved changes?',
                  message: 'Your edits are reverted to the last loaded config.yaml.',
                  confirmText: 'Discard',
                  danger: true,
                  onConfirm: doc.discard,
                })
              }
            >
              Discard
            </Button>
            <Button
              variant="primary"
              onClick={() => void doc.review()}
              disabled={!doc.dirty || doc.busy}
            >
              {doc.busy && !doc.preview && <Spinner />}
              Save
            </Button>
          </div>
        </div>
      )}

      {doc.preview && (
        <DiffModal
          preview={doc.preview}
          busy={doc.busy}
          showSecrets={showSecrets}
          onClose={doc.closePreview}
          onConfirm={() => void doc.confirmSave()}
        />
      )}
    </div>
  );
}

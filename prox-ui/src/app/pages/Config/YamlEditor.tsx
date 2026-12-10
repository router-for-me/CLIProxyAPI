import { useMemo } from 'react';
import CodeMirror from '@uiw/react-codemirror';
import { yaml } from '@codemirror/lang-yaml';
import { HighlightStyle, syntaxHighlighting } from '@codemirror/language';
import { RangeSetBuilder, type Extension } from '@codemirror/state';
import {
  Decoration,
  EditorView,
  ViewPlugin,
  type DecorationSet,
  type ViewUpdate,
} from '@codemirror/view';
import { tags } from '@lezer/highlight';
import { findSecrets } from './secrets';

const theme = EditorView.theme({
  '&': {
    height: '100%',
    backgroundColor: 'var(--surface)',
    color: 'var(--text-2)',
    fontSize: '13px',
  },
  '&.cm-focused': { outline: 'none' },
  '.cm-scroller': { fontFamily: 'var(--mono)', lineHeight: '1.6' },
  '.cm-content': { padding: '12px 0', caretColor: 'var(--text)' },
  '.cm-line': { padding: '0 16px 0 12px' },
  '.cm-gutters': {
    backgroundColor: 'var(--surface)',
    color: 'var(--faint)',
    border: 'none',
    paddingLeft: '8px',
  },
  '.cm-lineNumbers .cm-gutterElement': { minWidth: '36px', padding: '0 4px' },
  '.cm-foldGutter .cm-gutterElement': { color: 'var(--faint)' },
  '.cm-activeLine': { backgroundColor: 'var(--surface-hover)' },
  '.cm-activeLineGutter': { backgroundColor: 'transparent', color: 'var(--text-2)' },
  '.cm-cursor': { borderLeftColor: 'var(--text)' },
  '&.cm-focused .cm-selectionBackground, .cm-selectionBackground, ::selection': {
    backgroundColor: 'color-mix(in srgb, var(--focus) 28%, transparent) !important',
  },
  '.cm-selectionMatch': { backgroundColor: 'var(--raised)' },
  '.cm-matchingBracket': { backgroundColor: 'var(--raised)', outline: 'none' },
  '.cm-foldPlaceholder': { backgroundColor: 'var(--raised)', border: 'none', color: 'var(--muted)' },
  '.cm-panels': { backgroundColor: 'var(--surface)', color: 'var(--text)' },
  '.cm-panels.cm-panels-top': { borderBottom: '1px solid var(--border)' },
  '.cm-searchMatch': { backgroundColor: 'color-mix(in srgb, var(--warning) 25%, transparent)' },
  '.cm-searchMatch-selected': { backgroundColor: 'color-mix(in srgb, var(--warning) 45%, transparent)' },
  '.cm-tooltip': {
    backgroundColor: 'var(--surface)',
    border: '1px solid var(--border-strong)',
    color: 'var(--text)',
  },
  '.cm-secret, .cm-secret *': {
    color: 'transparent !important',
    textShadow: '0 0 7px var(--muted)',
  },
});

const highlight = HighlightStyle.define([
  { tag: [tags.propertyName, tags.definition(tags.propertyName)], color: 'var(--text)' },
  { tag: tags.comment, color: 'var(--faint)' },
  { tag: [tags.string, tags.special(tags.string), tags.content], color: 'var(--text-2)' },
  { tag: [tags.number, tags.bool, tags.null, tags.atom], color: 'var(--codex)' },
  { tag: [tags.punctuation, tags.separator, tags.squareBracket, tags.brace], color: 'var(--muted)' },
  { tag: [tags.meta, tags.labelName, tags.typeName], color: 'var(--warning)' },
]);

/** Blur credential values unless the user chose to show them. */
function secretMarks(view: EditorView): DecorationSet {
  const builder = new RangeSetBuilder<Decoration>();
  const mark = Decoration.mark({ class: 'cm-secret' });
  const { doc } = view.state;
  const lines: string[] = [];
  for (let n = 1; n <= doc.lines; n++) lines.push(doc.line(n).text);
  for (const [index, column] of findSecrets(lines)) {
    const line = doc.line(index + 1);
    builder.add(line.from + column, line.to, mark);
  }
  return builder.finish();
}

const maskSecrets = ViewPlugin.fromClass(
  class {
    decorations: DecorationSet;
    constructor(view: EditorView) {
      this.decorations = secretMarks(view);
    }
    update(update: ViewUpdate) {
      if (update.docChanged) this.decorations = secretMarks(update.view);
    }
  },
  { decorations: (plugin) => plugin.decorations }
);

export function YamlEditor({
  value,
  onChange,
  readOnly,
  showSecrets,
}: {
  value: string;
  onChange: (value: string) => void;
  readOnly: boolean;
  showSecrets: boolean;
}) {
  const extensions = useMemo<Extension[]>(
    () => [yaml(), theme, syntaxHighlighting(highlight), ...(showSecrets ? [] : [maskSecrets])],
    [showSecrets]
  );
  return (
    <CodeMirror
      value={value}
      onChange={onChange}
      readOnly={readOnly}
      theme="none"
      height="100%"
      extensions={extensions}
      basicSetup={{ highlightActiveLine: !readOnly, autocompletion: false }}
    />
  );
}

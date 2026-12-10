import { useEffect, useState } from 'react';
import { Dropdown, Empty, Input, Switch, cx } from '~/components/ui';
import { SECTIONS, matchesSearch, type SettingField, type SettingValue } from './settings';
import s from './ConfigPage.module.css';

/** Keeps the typed text while it is not yet a valid number. */
function NumberInput({
  value,
  min,
  unit,
  label,
  onChange,
}: {
  value: number;
  min: number;
  unit?: string;
  label: string;
  onChange: (value: number) => void;
}) {
  const [text, setText] = useState(String(value));
  useEffect(() => setText(String(value)), [value]);
  const parsed = Number(text);
  const invalid = text.trim() === '' || !Number.isInteger(parsed) || parsed < min;
  return (
    <span className={s.numberWrap}>
      <Input
        className={cx(s.numberInput, unit && s.withUnit, invalid && s.invalid)}
        inputMode="numeric"
        aria-label={label}
        aria-invalid={invalid}
        value={text}
        onChange={(e) => {
          setText(e.target.value);
          const next = Number(e.target.value);
          if (e.target.value.trim() !== '' && Number.isInteger(next) && next >= min) onChange(next);
        }}
        onBlur={() => invalid && setText(String(value))}
      />
      {unit && <span className={s.unit}>{unit}</span>}
    </span>
  );
}

function Control({
  field,
  value,
  onChange,
}: {
  field: SettingField;
  value: SettingValue;
  onChange: (value: SettingValue) => void;
}) {
  switch (field.type) {
    case 'boolean':
      return <Switch checked={value === true} onChange={onChange} label={field.label} />;
    case 'number':
      return (
        <NumberInput
          value={Number(value)}
          min={field.min}
          unit={field.unit}
          label={field.label}
          onChange={onChange}
        />
      );
    case 'text':
      return (
        <Input
          className={s.textInput}
          aria-label={field.label}
          spellCheck={false}
          placeholder={field.placeholder}
          value={String(value)}
          onChange={(e) => onChange(e.target.value)}
        />
      );
    case 'select': {
      const options = field.options.some((o) => o.value === value)
        ? field.options
        : [...field.options, { value: String(value), label: String(value) }];
      return <Dropdown value={String(value)} options={options} onChange={onChange} />;
    }
  }
}

export function SettingsView({
  query,
  valueOf,
  modified,
  onChange,
}: {
  query: string;
  valueOf: (id: string) => SettingValue;
  modified: (id: string) => boolean;
  onChange: (id: string, value: SettingValue) => void;
}) {
  const sections = SECTIONS.map((section) => ({
    ...section,
    fields: section.fields.filter((field) => matchesSearch(field, query.trim())),
  })).filter((section) => section.fields.length > 0);

  if (!sections.length) {
    return (
      <Empty title="No matching settings">
        Try another word, or switch to YAML to edit any key in config.yaml.
      </Empty>
    );
  }
  return (
    <div className={s.sections}>
      {sections.map((section) => (
        <section key={section.title}>
          <h2 className={s.sectionTitle}>{section.title}</h2>
          <div className={s.rows}>
            {section.fields.map((field) => (
              <div key={field.id} className={s.row}>
                <div className={s.rowText}>
                  <div className={s.rowLabel} title={field.path.join('.')}>
                    {field.label}
                    {modified(field.id) && <span className={s.modified} title="Unsaved change" />}
                    {field.restart && <span className={s.rowTag}>Restart required</span>}
                  </div>
                  <div className={s.rowDesc}>{field.description}</div>
                </div>
                <div className={s.rowControl}>
                  <Control
                    field={field}
                    value={valueOf(field.id)}
                    onChange={(value) => onChange(field.id, value)}
                  />
                </div>
              </div>
            ))}
          </div>
        </section>
      ))}
    </div>
  );
}

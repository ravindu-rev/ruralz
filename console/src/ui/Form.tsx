// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import {
  createContext,
  use,
  useEffect,
  useId,
  useRef,
  useState,
  type HTMLInputAutoCompleteAttribute,
  type HTMLInputTypeAttribute,
  type ReactNode,
} from "react";

/** What is wrong with a form's fields, by their names. */
export type FieldErrors = Readonly<Record<string, string | undefined>>;

const ErrorsContext = createContext<FieldErrors>({});

interface FormProps {
  readonly children: ReactNode;
  /** What is wrong with the fields, shown once the user tried to submit. */
  readonly errors?: FieldErrors;
  /** Called with a submit that has no errors. */
  readonly onSubmit: () => void;
  readonly label?: string;
}

/** A form that tells what is wrong beside each field and moves the focus to the first of them. */
export function Form({ children, errors = {}, onSubmit, label }: FormProps) {
  const ref = useRef<HTMLFormElement>(null);
  const [refusals, setRefusals] = useState(0);
  useEffect(() => {
    if (refusals > 0) {
      ref.current?.querySelector<HTMLElement>("[aria-invalid=true]")?.focus();
    }
  }, [refusals]);
  return (
    <form
      ref={ref}
      className="form"
      noValidate
      aria-label={label}
      onSubmit={(event) => {
        event.preventDefault();
        event.stopPropagation();
        if (Object.values(errors).some((error) => error !== undefined)) {
          setRefusals(refusals + 1);
        } else {
          setRefusals(0);
          onSubmit();
        }
      }}
    >
      <ErrorsContext value={refusals > 0 ? errors : {}}>{children}</ErrorsContext>
    </form>
  );
}

interface FieldProps {
  /** The field's name in the form's errors. */
  readonly name: string;
  readonly label: string;
  /** What the user needs to know to fill it in. */
  readonly hint?: ReactNode;
}

/** The attributes that tie a control to its label, hint and error. */
interface ControlAttributes {
  readonly id: string;
  readonly name: string;
  readonly "aria-describedby": string | undefined;
  readonly "aria-invalid": true | undefined;
}

/** A label, a control, a hint and what is wrong. */
export function Field({
  name,
  label,
  hint,
  children,
}: FieldProps & { children: (control: ControlAttributes) => ReactNode }) {
  const id = useId();
  const error = use(ErrorsContext)[name];
  const described = [
    ...(hint === undefined ? [] : [`${id}-hint`]),
    ...(error === undefined ? [] : [`${id}-error`]),
  ];
  return (
    <div className="field">
      <label htmlFor={id}>{label}</label>
      {children({
        id,
        name,
        "aria-describedby": described.length === 0 ? undefined : described.join(" "),
        "aria-invalid": error === undefined ? undefined : true,
      })}
      {hint !== undefined && (
        <p id={`${id}-hint`} className="hint">
          {hint}
        </p>
      )}
      {error !== undefined && (
        <p id={`${id}-error`} className="field-error">
          {error}
        </p>
      )}
    </div>
  );
}

interface TextFieldProps extends FieldProps {
  readonly value: string;
  readonly onChange: (value: string) => void;
  readonly type?: HTMLInputTypeAttribute;
  readonly autoComplete?: HTMLInputAutoCompleteAttribute;
  /** The keyboard a touch device offers. */
  readonly inputMode?: "numeric" | "text";
  /** Whether the value is an identifier, shown in the font of code. */
  readonly code?: boolean;
  /** Values the browser suggests. */
  readonly suggestions?: readonly string[];
}

/** A line of text. */
export function TextField({
  value,
  onChange,
  type = "text",
  autoComplete = "off",
  inputMode,
  code = false,
  suggestions = [],
  ...field
}: TextFieldProps) {
  const list = useId();
  return (
    <Field {...field}>
      {(control) => (
        <>
          <input
            {...control}
            type={type}
            value={value}
            onChange={(event) => {
              onChange(event.target.value);
            }}
            autoComplete={autoComplete}
            autoCapitalize="none"
            spellCheck={false}
            inputMode={inputMode}
            className={code ? "code" : undefined}
            list={suggestions.length > 0 ? list : undefined}
          />
          {suggestions.length > 0 && (
            <datalist id={list}>
              {suggestions.map((suggestion) => (
                <option key={suggestion} value={suggestion} />
              ))}
            </datalist>
          )}
        </>
      )}
    </Field>
  );
}

interface TextAreaFieldProps extends FieldProps {
  readonly value: string;
  readonly onChange: (value: string) => void;
  /** How many lines are in view. */
  readonly rows?: number;
  /** Whether the text is one for a machine, shown in the font of code. */
  readonly code?: boolean;
}

/** A text of several lines. */
export function TextAreaField({
  value,
  onChange,
  rows = 4,
  code = false,
  ...field
}: TextAreaFieldProps) {
  return (
    <Field {...field}>
      {(control) => (
        <textarea
          {...control}
          value={value}
          rows={rows}
          onChange={(event) => {
            onChange(event.target.value);
          }}
          autoComplete="off"
          autoCapitalize={code ? "none" : undefined}
          spellCheck={!code}
          className={code ? "code" : undefined}
        />
      )}
    </Field>
  );
}

interface FileFieldProps extends FieldProps {
  /** Called with the file the user chose, undefined once they chose none. */
  readonly onChange: (file: File | undefined) => void;
  /** The kinds of file the browser offers first, such as .json. */
  readonly accept?: string;
}

/** A file of the user's device. */
export function FileField({ onChange, accept, ...field }: FileFieldProps) {
  return (
    <Field {...field}>
      {(control) => (
        <input
          {...control}
          type="file"
          accept={accept}
          onChange={(event) => {
            onChange(event.target.files?.[0]);
          }}
        />
      )}
    </Field>
  );
}

interface SelectFieldProps<T extends string> extends FieldProps {
  readonly value: T;
  readonly onChange: (value: T) => void;
  readonly options: readonly { readonly value: T; readonly text: string }[];
}

/** A choice of one from a list. */
export function SelectField<T extends string>({
  value,
  onChange,
  options,
  ...field
}: SelectFieldProps<T>) {
  return (
    <Field {...field}>
      {(control) => (
        <select
          {...control}
          value={value}
          onChange={(event) => {
            const chosen = options.find((option) => option.value === event.target.value);
            if (chosen !== undefined) {
              onChange(chosen.value);
            }
          }}
        >
          {options.map((option) => (
            <option key={option.value} value={option.value}>
              {option.text}
            </option>
          ))}
        </select>
      )}
    </Field>
  );
}

/** One of the things a user may choose several of. */
export interface Choice {
  readonly value: string;
  readonly text: string;
  /** Why it cannot be chosen. */
  readonly refusal: string | undefined;
}

interface ChoicesProps {
  readonly name: string;
  readonly label: string;
  readonly choices: readonly Choice[];
  /** What to say when there is nothing to choose. */
  readonly empty: string;
  readonly chosen: ReadonlySet<string>;
  readonly onChange: (chosen: ReadonlySet<string>) => void;
}

/** A choice of several from a list, a box for each. */
export function Choices({ name, label, choices, empty, chosen, onChange }: ChoicesProps) {
  const id = useId();
  const error = use(ErrorsContext)[name];
  return (
    <fieldset
      className="choices"
      tabIndex={error === undefined ? undefined : -1}
      aria-invalid={error === undefined ? undefined : true}
      aria-describedby={error === undefined ? undefined : id}
    >
      <legend>{label}</legend>
      {choices.length === 0 && <p className="hint">{empty}</p>}
      <div className="scroll">
        {choices.map(({ value, text, refusal }) => (
          <CheckField
            key={value}
            label={text}
            checked={chosen.has(value)}
            refusal={refusal}
            onChange={(checked) => {
              const next = new Set(chosen);
              if (checked) {
                next.add(value);
              } else {
                next.delete(value);
              }
              onChange(next);
            }}
          />
        ))}
      </div>
      {error !== undefined && (
        <p id={id} className="field-error">
          {error}
        </p>
      )}
    </fieldset>
  );
}

interface CheckFieldProps {
  readonly label: ReactNode;
  readonly checked: boolean;
  readonly onChange: (checked: boolean) => void;
  /** Why the box cannot be changed. */
  readonly refusal?: string | undefined;
}

/** A box to check, with its label beside it. */
export function CheckField({ label, checked, onChange, refusal }: CheckFieldProps) {
  const reason = useId();
  return (
    <div className="check">
      <label>
        <input
          type="checkbox"
          checked={checked}
          disabled={refusal !== undefined}
          aria-describedby={refusal === undefined ? undefined : reason}
          onChange={(event) => {
            onChange(event.target.checked);
          }}
        />
        <span>{label}</span>
      </label>
      {refusal !== undefined && (
        <span id={reason} className="hint">
          {refusal}
        </span>
      )}
    </div>
  );
}

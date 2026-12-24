// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useRef, useState } from "react";

/** A place in a text as compilers count it: from 1, the column in characters. */
export interface Position {
  readonly line: number;
  readonly column: number;
}

/** The fewest lines the field has room for. */
const fewest = 12;

/** The most characters of a line that the field is as wide as; it scrolls through a longer one. */
const widest = 2_000;

/** Returns where in a text a place is, the end of its line for a column past it. */
export function offsetOf(text: string, { line, column }: Position): number {
  let start = 0;
  for (let n = 1; n < line; n += 1) {
    const end = text.indexOf("\n", start);
    if (end === -1) {
      return text.length;
    }
    start = end + 1;
  }
  const end = text.indexOf("\n", start);
  const characters = Array.from(text.slice(start, end === -1 ? undefined : end));
  return start + characters.slice(0, Math.max(0, column - 1)).join("").length;
}

/** Returns the place of an offset in a text. */
export function positionOf(text: string, offset: number): Position {
  const before = text.slice(0, offset).split("\n");
  return { line: before.length, column: Array.from(before.at(-1) ?? "").length + 1 };
}

interface TextEditorProps {
  /** What the text is of, such as a file's path. */
  readonly name: string;
  /** The text, its lines ended by line feeds. */
  readonly value: string;
  readonly onChange: (value: string) => void;
  /** Where to put the cursor. */
  readonly at?: Position | undefined;
  /** Called once the cursor is where at says. */
  readonly onPlaced?: () => void;
}

/** A field for a text of any length with its line numbers, which names the cursor's place. */
export function TextEditor({ name, value, onChange, at, onPlaced }: TextEditorProps) {
  const box = useRef<HTMLDivElement>(null);
  const area = useRef<HTMLTextAreaElement>(null);
  const [cursor, setCursor] = useState(0);
  const lines = value.split("\n");
  const { line, column } = positionOf(value, cursor);
  useEffect(() => {
    const field = area.current;
    if (field === null || at === undefined) {
      return;
    }
    const offset = offsetOf(field.value, at);
    field.setSelectionRange(offset, offset);
    field.focus();
    if (box.current !== null) {
      // The field is as tall as its text, so it is the box around it that scrolls.
      const middle = (field.clientHeight * (at.line - 0.5)) / field.rows;
      box.current.scrollTop = middle - box.current.clientHeight / 2;
    }
    onPlaced?.();
  }, [at, onPlaced]);
  const follow = (field: HTMLTextAreaElement) => {
    setCursor(field.selectionStart);
  };
  return (
    <div className="text-editor">
      <div ref={box} className="text">
        <div className="sheet">
          <pre aria-hidden="true">
            {numbers(1, line - 1)}
            <strong>{`${String(line)}\n`}</strong>
            {numbers(line + 1, lines.length)}
          </pre>
          <textarea
            ref={area}
            aria-label={`Text of ${name}`}
            value={value}
            rows={Math.max(fewest, lines.length)}
            cols={Math.min(widest, longest(lines)) + 1}
            wrap="off"
            autoComplete="off"
            autoCapitalize="none"
            spellCheck={false}
            onChange={(event) => {
              onChange(event.target.value);
              follow(event.target);
            }}
            onFocus={(event) => {
              follow(event.target);
            }}
            onSelect={(event) => {
              follow(event.currentTarget);
            }}
          />
        </div>
      </div>
      <p className="hint">
        Line {line} of {lines.length}, column {column}
      </p>
    </div>
  );
}

/** Returns the length of the longest line. */
function longest(lines: readonly string[]): number {
  let length = 0;
  for (const text of lines) {
    length = Math.max(length, text.length);
  }
  return length;
}

/** Returns the numbers of some lines, each on its own. */
function numbers(from: number, to: number): string {
  let text = "";
  for (let n = from; n <= to; n += 1) {
    text += `${String(n)}\n`;
  }
  return text;
}

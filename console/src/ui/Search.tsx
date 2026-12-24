// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

interface SearchProps {
  readonly label: string;
  readonly value: string;
  readonly onChange: (value: string) => void;
}

/** Reports whether any of a row's words holds what the user filters by. */
export function matches(filter: string, ...words: readonly string[]): boolean {
  const text = filter.trim().toLowerCase();
  return words.some((word) => word.toLowerCase().includes(text));
}

/** A line of text that filters the list under it while the user types. */
export function Search({ label, value, onChange }: SearchProps) {
  return (
    <input
      type="search"
      className="search"
      aria-label={label}
      placeholder={label}
      value={value}
      autoComplete="off"
      spellCheck={false}
      onChange={(event) => {
        onChange(event.target.value);
      }}
    />
  );
}

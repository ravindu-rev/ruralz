// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/** The schema level for each apiVersion, one a line. */
export function SchemaLevels({ levels }: { levels: Readonly<Record<string, number>> }) {
  return (
    <ul className="lines">
      {Object.entries(levels).map(([version, level]) => (
        <li key={version}>
          <code>{version}</code> {level}
        </li>
      ))}
    </ul>
  );
}

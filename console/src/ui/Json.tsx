// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { printableLines } from "../api/path";

/** A value as indented JSON, with every invisible character of its texts written as its code. */
export function Json({ value }: { value: unknown }) {
  return (
    <pre>
      <code>{printableLines(JSON.stringify(value, null, 2)).join("\n")}</code>
    </pre>
  );
}

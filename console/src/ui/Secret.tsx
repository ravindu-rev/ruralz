// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { CopyButton } from "./Copy";

/** A credential that Ruralz Control shows once, whole and ready to copy. */
export function Secret({ label, value }: { label: string; value: string }) {
  return (
    <div className="secret">
      <span className="secret-label">{label}</span>
      <code>{value}</code>
      <CopyButton text={value} what={label.toLowerCase()} />
    </div>
  );
}

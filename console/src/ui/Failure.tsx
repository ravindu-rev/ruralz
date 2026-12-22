// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import { ProblemError } from "../api/errors";
import type { Diagnostic } from "../api/schema.gen";

interface FailureProps {
  readonly error: Error;
  /** What did not work, such as "The replicas could not be read". */
  readonly title?: string;
  /** What the user can do about it, such as a button that tries again. */
  readonly children?: ReactNode;
}

/** Tells what failed and why, with the code and the request ID that Ruralz Control's log names. */
export function Failure({ error, title, children }: FailureProps) {
  return (
    <div className="notice bad" role="alert">
      <div>
        {title !== undefined && <strong>{title}. </strong>}
        {error.message}
        {error instanceof ProblemError && (
          <>
            {" "}
            <span className="origin">
              <code>{error.code}</code>, request <code>{error.requestId}</code>
            </span>
            {error.diagnostics.length > 0 && <Diagnostics items={error.diagnostics} />}
          </>
        )}
      </div>
      {children}
    </div>
  );
}

/** The findings of a refused Bundle or definition. */
export function Diagnostics({ items }: { items: readonly Diagnostic[] }) {
  return (
    <ul className="diagnostics">
      {items.map((item, index) => (
        <li key={index}>
          <code>{item.code}</code> {item.severity === "warning" && "warning, "}
          {placeOf(item)}
          {item.message}
          {item.hint !== undefined && <div className="hint">{item.hint}</div>}
        </li>
      ))}
    </ul>
  );
}

/** Names the file, line and column or the resource of a finding, followed by a colon. */
function placeOf({ file, line, column, resource }: Diagnostic): string {
  if (file !== undefined) {
    return `${[file, line, column].filter((part) => part !== undefined).join(":")}: `;
  }
  return resource === undefined ? "" : `${resource.kind} ${resource.name}: `;
}

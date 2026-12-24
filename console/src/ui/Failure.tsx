// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import { ProblemError } from "../api/errors";
import { Diagnostics } from "./Diagnostics";
import { durationText } from "./timeText";

interface FailureProps {
  readonly error: Error;
  /** What did not work, such as "The replicas could not be read". */
  readonly title?: string;
  /** What the user can do about it, such as a button that tries again. */
  readonly children?: ReactNode;
}

/**
 * Tells what failed and why, when it may work again, and the code and the request ID that Ruralz
 * Control's log names.
 */
export function Failure({ error, title, children }: FailureProps) {
  const wait = error instanceof ProblemError ? error.retryAfter : undefined;
  return (
    <div className="notice bad" role="alert">
      <div>
        {title !== undefined && <strong>{title}. </strong>}
        {error.message}
        {wait !== undefined && ` Try again in ${durationText(wait)}.`}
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

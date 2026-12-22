// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import { ProblemError } from "../api/errors";
import { Diagnostics } from "./Diagnostics";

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

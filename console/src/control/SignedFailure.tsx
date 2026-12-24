// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { ProblemError } from "../api/errors";
import { Failure } from "../ui/Failure";
import { Link } from "../ui/Link";
import { toKeys } from "./places";

/** The code of a deployment without an online key that an anchor set lists. */
const noSigningKey = "RZ-CP-014";

/** Tells why something was refused, and where to go when that is a missing online key. */
export function SignedFailure({ error }: { error: Error }) {
  return (
    <Failure error={error}>
      {error instanceof ProblemError && error.code === noSigningKey && (
        <Link to={toKeys}>Keys in Settings</Link>
      )}
    </Failure>
  );
}

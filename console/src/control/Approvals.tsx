// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Approval } from "../api/schema.gen";
import { countText } from "../ui/count";
import type { Fact } from "../ui/Facts";
import { Time } from "../ui/Time";

/**
 * Returns who approved a change and when, as a property of it. It has no value while someone still
 * has to be the first, which the state of the change says.
 */
export function approvalsFact(approvals: readonly Approval[], needs: number): Fact {
  const name = "Approvals";
  if (approvals.length === 0) {
    return { name, value: needs === 0 && "None needed" };
  }
  return {
    name,
    value: (
      <>
        {approvals.length} of {countText(needs, "approval")}
        <ul className="lines">
          {approvals.map(({ user, at }) => (
            <li key={user}>
              {user}, <Time value={at} />
            </li>
          ))}
        </ul>
      </>
    ),
  };
}

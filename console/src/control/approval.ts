// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Approval, Source } from "../api/schema.gen";
import { countText } from "../ui/count";

/** Returns how many of the approvals that are needed were given, and by whom. */
export function approvalsText(approvals: readonly Approval[], needs: number): string {
  const given = `${approvals.length} of ${countText(needs, "approval")}`;
  return approvals.length === 0
    ? given
    : `${given}, by ${approvals.map(({ user }) => user).join(" and ")}`;
}

/** What separation of duties looks at. */
export interface Approved {
  readonly source: Source;
  readonly approvals: readonly Approval[];
  /** Who asked for it: the operator who started a revert or retried a promotion. */
  readonly askedBy: string | undefined;
}

/**
 * Returns why a user may not approve a change, or undefined when they may: nobody approves what
 * they authored or asked for, and a second approval of one user counts once.
 */
export function ownRefusal(user: string, change: Approved): string | undefined {
  if (change.askedBy === user) {
    return "You asked for this, so someone else approves it.";
  }
  if (change.source.authors?.some((author) => author.user === user) === true) {
    return "You authored this change, so someone else approves it.";
  }
  return change.approvals.some((approval) => approval.user === user)
    ? "You approved it already: it waits for someone else."
    : undefined;
}

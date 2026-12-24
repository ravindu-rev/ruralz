// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Principal, Promotion, PromotionState } from "../api/schema.gen";
import { refusal, type Target } from "../app/permissions";
import type { State } from "../ui/Badge";
import { ownRefusal } from "./approval";

/** What each state of a promotion is called. */
export const promotionStates: Readonly<Record<PromotionState, State>> = {
  "awaiting-approval": { tone: "warn", text: "Awaits approval" },
  queued: { tone: "neutral", text: "Queued" },
  running: { tone: "info", text: "Running" },
  complete: { tone: "ok", text: "Complete" },
  stopped: { tone: "bad", text: "Stopped" },
  rejected: { tone: "neutral", text: "Rejected" },
  replaced: { tone: "neutral", text: "Replaced" },
};

/** What a user may do to a promotion. */
export type PromotionAction = "approve" | "reject" | "retry";

/** Returns the actions that Ruralz Control takes on a promotion as it stands, for the right roles. */
export function promotionActionsOf({ state }: Promotion): readonly PromotionAction[] {
  switch (state) {
    case "awaiting-approval":
      return ["approve", "reject"];
    case "queued":
      return ["reject"];
    case "stopped":
      return ["retry"];
    case "running":
    case "complete":
    case "rejected":
    case "replaced":
      return [];
  }
}

/**
 * Returns why a user may not take an action that promotionActionsOf names, by their roles or since
 * the change is their own, or undefined.
 */
export function promotionRefusal(
  promotion: Promotion,
  action: PromotionAction,
  principal: Principal,
): string | undefined {
  for (const target of targetsOf(promotion)) {
    const refused = refusal(principal, `promotions.${action}`, target);
    if (refused !== undefined) {
      return refused;
    }
  }
  const { source, approvals, requestedBy } = promotion;
  return action === "approve"
    ? ownRefusal(principal.user, { source, approvals, askedBy: requestedBy })
    : undefined;
}

/**
 * Returns what a role must cover to decide on a promotion: the Environment of a Revision's, and
 * every Environment and Cluster that one of definitions changes. The Environment that a moved or
 * deleted Cluster leaves must be covered too, which only Ruralz Control knows, so its answer may
 * still be a refusal there.
 */
function targetsOf({ kind, environment, changes = [] }: Promotion): readonly Target[] {
  if (kind === "revision") {
    return [{ environment: environment ?? "" }];
  }
  return changes.map(({ kind: changed, name, cluster }) =>
    changed === "Environment"
      ? { environment: name }
      : { cluster: name, ...(cluster !== undefined && { environment: cluster.environment }) },
  );
}

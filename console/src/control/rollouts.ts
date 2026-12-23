// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Answer } from "../api/client";
import type { Principal, Rollout, RolloutState } from "../api/schema.gen";
import { refusal } from "../app/permissions";
import type { State } from "../ui/Badge";
import { ownRefusal } from "./approval";

/** Takes the Rollouts out of a page. */
export function rolloutsOf(page: Answer<"rollouts.list">): readonly Rollout[] {
  return page.rollouts;
}

/** What each state of a Rollout is called. */
export const rolloutStates: Readonly<Record<RolloutState, State>> = {
  pending: { tone: "neutral", text: "Pending" },
  canary: { tone: "info", text: "Canary" },
  progressing: { tone: "info", text: "Progressing" },
  paused: { tone: "warn", text: "Paused" },
  complete: { tone: "ok", text: "Complete" },
  "rolled-back": { tone: "bad", text: "Rolled back" },
  failed: { tone: "bad", text: "Failed" },
};

/** Why a revert needs an approval, each as what it has. */
export const holdReasons: Readonly<
  Record<NonNullable<Rollout["held"]>["reasons"][number], string>
> = {
  "older-target": "an older target than the Revision replaced last",
  "security-impact": "security impact",
  "capability-grant": "a Capability grant",
  "unknown-impact": "an impact that cannot be told",
};

/**
 * Returns why a Rollout stands where it does. That an operator paused it is no reason of its own:
 * who did is told apart from it.
 */
export function reasonOf({ reason, pausedBy }: Rollout): string | undefined {
  return pausedBy !== undefined && reason === `paused by ${pausedBy}` ? undefined : reason;
}

/** Reports whether a Rollout leaves its state no more. */
export function hasEnded({ state }: Rollout): boolean {
  return state === "complete" || state === "rolled-back" || state === "failed";
}

/** Reports whether a revert waits for an approval. */
export function isHeld({ state, held }: Rollout): boolean {
  return state === "pending" && held !== undefined && (held.approvals ?? []).length < held.needs;
}

/** Reports whether a Rollout is on its way back to the Revision before it. */
export function isReverting(rollout: Rollout): boolean {
  return rollout.revert !== undefined && !hasEnded(rollout);
}

/**
 * Returns where a Rollout stands. One that goes back keeps its state until that ended, and one
 * that is held is pending, neither of which says what matters.
 */
export function standingOf(rollout: Rollout): State {
  if (isReverting(rollout)) {
    return { tone: "warn", text: "Rolling back" };
  }
  return isHeld(rollout)
    ? { tone: "warn", text: "Held for approval" }
    : rolloutStates[rollout.state];
}

/** What an operator or an approver may do to a Rollout. */
export type RolloutAction = "approve" | "reject" | "pause" | "resume" | "rollback";

/** Returns the actions that Ruralz Control takes on a Rollout as it stands, for the right roles. */
export function actionsOf(rollout: Rollout): readonly RolloutAction[] {
  if (isReverting(rollout)) {
    return [];
  }
  const { state, startedBy, short = false, anyMembers = false } = rollout;
  switch (state) {
    case "pending":
      if (isHeld(rollout)) {
        return ["approve", "reject"];
      }
      return [
        ...(startedBy === undefined ? [] : (["reject"] as const)),
        ...(anyMembers ? [] : (["resume"] as const)),
      ];
    case "paused":
      // A pause for too few Nodes ends by itself, unless an operator pauses it too.
      return short ? ["pause", "resume", "rollback"] : ["resume", "rollback"];
    case "canary":
    case "progressing":
      return ["pause", "rollback"];
    case "complete":
    case "rolled-back":
    case "failed":
      return [];
  }
}

/** The code of a Revision that holds a revoked API key hash, which is never delivered again. */
const tombstoned = "RZ-CP-023";

/**
 * Returns why a user may not take an action that actionsOf names, by their roles, since the revert
 * is their own or since the Revision before is never delivered again, or undefined.
 */
export function rolloutRefusal(
  rollout: Rollout,
  action: RolloutAction,
  principal: Principal,
): string | undefined {
  const { cluster, environment, source, held, startedBy, state, code } = rollout;
  const role = refusal(principal, `rollouts.${action}`, { cluster, environment });
  if (role !== undefined) {
    return role;
  }
  if (action === "rollback" && state === "paused" && code === tombstoned) {
    return "The Revision before holds a revoked API key hash, which is never delivered again.";
  }
  return action === "approve"
    ? ownRefusal(principal.user, {
        source,
        approvals: held?.approvals ?? [],
        askedBy: startedBy,
      })
    : undefined;
}

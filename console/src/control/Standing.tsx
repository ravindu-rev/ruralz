// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Promotion, Rollout } from "../api/schema.gen";
import { StateBadge } from "../ui/Badge";
import { revisionText } from "../ui/Digest";
import { listText } from "../ui/list";
import { approvalsText } from "./approval";
import { promotionStates } from "./promotions";
import { holdReasons, isHeld, isReverting, reasonOf, rolloutStates, standingOf } from "./rollouts";
import { Why } from "./Why";

/** Returns what a Rollout's state leaves out: who paused it, where it returns to, what it lacks. */
export function standingText(rollout: Rollout): string {
  const { state, previous, revert, held, pausedFrom, pausedBy, short, anyMembers } = rollout;
  if (isReverting(rollout)) {
    const to =
      previous === undefined
        ? "Takes the Revision back, as the Cluster had none before"
        : `Returns to ${revisionText(previous)}`;
    return `${to}${revert?.by === undefined ? "" : `, for ${revert.by}`}.`;
  }
  if (isHeld(rollout) && held !== undefined) {
    const reasons = listText(held.reasons.map((reason) => holdReasons[reason]));
    return `${approvalsText(held.approvals ?? [], held.needs)}, needed for ${reasons}.`;
  }
  if (state === "paused") {
    const from =
      pausedFrom === undefined ? "" : ` in ${rolloutStates[pausedFrom].text.toLowerCase()}`;
    const by = pausedBy === undefined ? "" : ` by ${pausedBy}`;
    return `Paused${from}${by}.${short === true ? " It goes on once enough Nodes returned." : ""}`;
  }
  return state === "pending" && anyMembers === true ? "It goes on with the Nodes connected." : "";
}

/** Where a Rollout stands and why. */
export function RolloutStanding({ rollout }: { rollout: Rollout }) {
  const { code } = rollout;
  const reason = reasonOf(rollout);
  const text = standingText(rollout);
  return (
    <>
      <StateBadge state={standingOf(rollout)} />
      {text !== "" && <p>{text}</p>}
      {(code ?? reason) !== undefined && (
        <p>
          <Why code={code} reason={reason} />
        </p>
      )}
    </>
  );
}

/** Where a promotion stands and why. */
export function PromotionStanding({ promotion }: { promotion: Promotion }) {
  const { state, reason, needs, approvals } = promotion;
  return (
    <>
      <StateBadge state={promotionStates[state]} />
      {state === "awaiting-approval" && <p>{approvalsText(approvals, needs)}.</p>}
      {reason !== undefined && (
        <p>
          <Why reason={reason} />
        </p>
      )}
    </>
  );
}

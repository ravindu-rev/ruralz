// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render } from "@testing-library/react";
import { expect, test } from "vitest";
import type { Promotion, Rollout } from "../api/schema.gen";
import { inMinutes } from "../test/browser";
import { omit, promotionOf, rolloutOf } from "../test/fleet";
import { textOf } from "../test/render";
import { PromotionStanding, RolloutStanding } from "./Standing";

const revert = { at: inMinutes(-1) };
const back = rolloutOf({ state: "progressing", revert });

test.each<[string, Rollout, string]>([
  ["one that is on its way", rolloutOf(), "Canary"],
  [
    "one an operator paused",
    rolloutOf({
      state: "paused",
      pausedFrom: "canary",
      pausedBy: "bo",
      reason: "paused by bo",
    }),
    "PausedPaused in canary by bo.",
  ],
  [
    "one a gate paused",
    rolloutOf({
      state: "paused",
      pausedFrom: "progressing",
      code: "RZ-CP-013",
      reason: "RZ-CP-013: gate errors has no value",
    }),
    "PausedPaused in progressing.Gate errors has no value. RZ-CP-013",
  ],
  [
    "one with too few Nodes",
    rolloutOf({ state: "paused", pausedFrom: "canary", short: true, reason: "3 of 9 connected" }),
    "PausedPaused in canary. It goes on once enough Nodes returned.3 of 9 connected.",
  ],
  [
    "one resumed without all its Nodes",
    rolloutOf({ state: "pending", anyMembers: true }),
    "PendingIt goes on with the Nodes connected.",
  ],
  ["one that goes back by itself", back, "Rolling backReturns to rev-bbbbbbbbbbbb."],
  [
    "one an operator rolls back",
    { ...back, revert: { ...revert, by: "bo" } },
    "Rolling backReturns to rev-bbbbbbbbbbbb, for bo.",
  ],
  [
    "the first of a Cluster, which has nothing to go back to",
    omit(back, "previous"),
    "Rolling backTakes the Revision back, as the Cluster had none before.",
  ],
  [
    "a held revert",
    rolloutOf({
      state: "pending",
      startedBy: "cy",
      held: {
        reasons: ["older-target", "security-impact", "capability-grant", "unknown-impact"],
        needs: 2,
        approvals: [{ user: "bo", at: inMinutes(-1) }],
      },
    }),
    "Held for approval1 of 2 approvals, by bo. It needs them for an older target than the Revision replaced last, security impact, a Capability grant, an impact that cannot be told.",
  ],
])("a Rollout says about itself: %s", (_, rollout, want) => {
  const { container } = render(<RolloutStanding rollout={rollout} />);
  expect(textOf(container)).toBe(want);
});

test.each<[string, Partial<Promotion>, string]>([
  ["what it waits for", { needs: 2 }, "Awaits approval0 of 2 approvals."],
  [
    "why it stopped",
    { state: "stopped", reason: "Rollout 01J9ZK3M7Q8R2T4V6X8Y0A1B2C failed" },
    "StoppedRollout 01J9ZK3M7Q8R2T4V6X8Y0A1B2C failed.",
  ],
  ["only its state", { state: "running" }, "Running"],
])("a promotion says about itself: %s", (_, change, want) => {
  const { container } = render(<PromotionStanding promotion={promotionOf(change)} />);
  expect(textOf(container)).toBe(want);
});

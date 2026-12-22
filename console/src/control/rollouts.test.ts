// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import type { Grant, Principal, RolloutDetail } from "../api/schema.gen";
import { inMinutes } from "../test/browser";
import { global } from "../test/data";
import { inCluster, inEnvironment, omit, rolloutOf } from "../test/fleet";
import {
  actionsOf,
  hasEnded,
  isHeld,
  isReverting,
  rolloutRefusal,
  standingOf,
  type RolloutAction,
} from "./rollouts";

const approval = { user: "bo", at: inMinutes(-1) };
const revert = { at: inMinutes(-1) };
/** A revert that ana started and that needs an approval. */
const held = rolloutOf({
  state: "pending",
  startedBy: "cy",
  held: { reasons: ["security-impact"], needs: 1 },
});
const approved = { reasons: ["security-impact"], needs: 1, approvals: [approval] } as const;

test.each<[string, Partial<RolloutDetail>, string, string, RolloutAction[]]>([
  ["a new one", { state: "pending" }, "neutral", "Pending", ["resume"]],
  [
    "one resumed without all its Nodes",
    { state: "pending", anyMembers: true },
    "neutral",
    "Pending",
    [],
  ],
  ["a held revert", held, "warn", "Held for approval", ["approve", "reject"]],
  [
    "a revert that was approved",
    { ...held, held: approved },
    "neutral",
    "Pending",
    ["reject", "resume"],
  ],
  ["a canary", { state: "canary" }, "info", "Canary", ["pause", "rollback"]],
  ["one after its canary", { state: "progressing" }, "info", "Progressing", ["pause", "rollback"]],
  ["a paused one", { state: "paused" }, "warn", "Paused", ["resume", "rollback"]],
  [
    "one that waits for Nodes, which an operator may keep paused",
    { state: "paused", short: true },
    "warn",
    "Paused",
    ["pause", "resume", "rollback"],
  ],
  ["one that goes back", { state: "progressing", revert }, "warn", "Rolling back", []],
  ["a complete one", { state: "complete" }, "ok", "Complete", []],
  ["one that went back", { state: "rolled-back", revert }, "bad", "Rolled back", []],
  ["one whose way back failed", { state: "failed", revert }, "bad", "Failed", []],
])("%s stands and may be acted on as the engine takes it", (_, change, tone, text, actions) => {
  const rollout = rolloutOf(change);
  expect(standingOf(rollout)).toEqual({ tone, text });
  expect(actionsOf(rollout)).toEqual(actions);
});

test("the state alone does not say what is held or goes back", () => {
  expect([isHeld(held), isHeld(rolloutOf({ ...held, held: approved }))]).toEqual([true, false]);
  expect(isHeld(rolloutOf())).toBe(false);
  expect(isReverting(rolloutOf({ revert }))).toBe(true);
  expect(isReverting(rolloutOf({ state: "rolled-back", revert }))).toBe(false);
  expect(hasEnded(rolloutOf({ state: "paused" }))).toBe(false);
});

describe("an action needs", () => {
  const by = (user: string, ...grants: Grant[]): Principal => ({
    kind: "session",
    user,
    grants,
    expires: inMinutes(60),
  });

  test("the operator role where the Rollout is", () => {
    const rollout = rolloutOf();
    expect(rolloutRefusal(rollout, "pause", by("dan", inCluster("operator", "prod-eu")))).toBe(
      undefined,
    );
    expect(rolloutRefusal(rollout, "pause", by("dan", inEnvironment("operator", "prod")))).toBe(
      undefined,
    );
    expect(rolloutRefusal(rollout, "rollback", by("dan", inCluster("operator", "prod-us")))).toBe(
      "Needs the operator role for Cluster prod-eu or Environment prod.",
    );
  });

  test("another approver than whoever started or authored a revert", () => {
    const approver = global("approver");
    expect(rolloutRefusal(held, "approve", by("dan", approver))).toBeUndefined();
    expect(rolloutRefusal(held, "approve", by("cy", approver))).toBe(
      "You asked for this, so someone else approves it.",
    );
    expect(rolloutRefusal(held, "approve", by("ana", approver))).toBe(
      "You authored this change, so someone else approves it.",
    );
    const two = { ...held, held: { ...approved, needs: 2 } };
    expect(rolloutRefusal(two, "approve", by("bo", approver))).toBe(
      "You approved it already: it waits for someone else.",
    );
    expect(rolloutRefusal(held, "approve", by("cy", global("viewer")))).toBe(
      "Needs the approver role for Cluster prod-eu or Environment prod.",
    );
    // Whoever started it may still discard it, with the operator's role.
    expect(rolloutRefusal(held, "reject", by("cy", global("operator")))).toBeUndefined();
    expect(rolloutRefusal(omit(held, "held"), "approve", by("dan", approver))).toBeUndefined();
  });
});

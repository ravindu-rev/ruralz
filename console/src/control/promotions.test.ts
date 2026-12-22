// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import type { Grant, Principal, Promotion, PromotionState } from "../api/schema.gen";
import { inMinutes } from "../test/browser";
import { global } from "../test/data";
import { inEnvironment, omit, promotionOf } from "../test/fleet";
import {
  promotionActionsOf,
  promotionRefusal,
  promotionStates,
  type PromotionAction,
} from "./promotions";

test.each<[PromotionState, string, string, PromotionAction[]]>([
  ["awaiting-approval", "warn", "Awaits approval", ["approve", "reject"]],
  ["queued", "neutral", "Queued", ["reject"]],
  ["running", "info", "Running", []],
  ["complete", "ok", "Complete", []],
  ["stopped", "bad", "Stopped", ["retry"]],
  ["rejected", "neutral", "Rejected", []],
  ["replaced", "neutral", "Replaced", []],
])("a promotion that is %s", (state, tone, text, actions) => {
  expect(promotionStates[state]).toEqual({ tone, text });
  expect(promotionActionsOf(promotionOf({ state }))).toEqual(actions);
});

const by = (user: string, ...grants: Grant[]): Principal => ({
  kind: "session",
  user,
  grants,
  expires: inMinutes(60),
});

test("a Revision's promotion needs a role in its Environment, and an approver who is not its author", () => {
  const promotion = promotionOf({ requestedBy: "cy" });
  const prod = inEnvironment("approver", "prod");
  expect(promotionRefusal(promotion, "approve", by("bo", prod))).toBeUndefined();
  expect(promotionRefusal(promotion, "approve", by("bo", inEnvironment("approver", "dev")))).toBe(
    "Needs the approver role for Environment prod.",
  );
  expect(promotionRefusal(promotion, "approve", by("ana", prod))).toBe(
    "You authored this change, so someone else approves it.",
  );
  expect(promotionRefusal(promotion, "approve", by("cy", prod))).toBe(
    "You asked for this, so someone else approves it.",
  );
  expect(promotionRefusal(promotion, "reject", by("ana", prod))).toBeUndefined();
  expect(promotionRefusal(promotion, "retry", by("bo", prod))).toBe(
    "Needs the operator role for Environment prod.",
  );
  expect(promotionRefusal(promotion, "retry", by("bo", inEnvironment("operator", "prod")))).toBe(
    undefined,
  );
});

test("one of definitions needs a role on everything it changes", () => {
  const definitions: Promotion = {
    ...omit(promotionOf(), "environment", "digest"),
    kind: "definitions",
    changes: [
      { kind: "Environment", name: "prod", environment: {}, relaxes: ["requireApproval"] },
      { kind: "Cluster", name: "dev-eu", cluster: { environment: "dev" }, relaxes: [] },
      { kind: "Cluster", name: "old", deleted: true, relaxes: [] },
    ],
  };
  const [prod, dev] = [inEnvironment("approver", "prod"), inEnvironment("approver", "dev")];
  expect(promotionRefusal(definitions, "approve", by("bo", global("approver")))).toBeUndefined();
  expect(promotionRefusal(definitions, "approve", by("bo", prod))).toBe(
    "Needs the approver role for Cluster dev-eu or Environment dev.",
  );
  // Where a deleted Cluster is only Ruralz Control tells, so the Cluster alone is asked for.
  expect(promotionRefusal(definitions, "reject", by("bo", prod, dev))).toBe(
    "Needs the approver role for Cluster old.",
  );
});

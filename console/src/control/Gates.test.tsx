// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render, screen } from "@testing-library/react";
import { describe, expect, test } from "vitest";
import type { GateValue, RolloutDetail } from "../api/schema.gen";
import { inMinutes } from "../test/browser";
import { omit, rolloutOf } from "../test/fleet";
import { renderWith, textOf } from "../test/render";
import { BatchGate, valueText } from "./Gates";

const value = (change: Partial<GateValue>): GateValue => ({
  name: "checkout-errors",
  holds: true,
  ...change,
});

test.each<[string, Partial<GateValue>, string]>([
  ["holds", { value: "0.2" }, "is 0.2, which holds"],
  ["does not hold", { value: "0.7", holds: false }, "is 0.7, which does not hold"],
  ["was not asked for", { holds: false }, "has no value yet"],
  [
    "cannot be read",
    { holds: false, error: "the store answered 503" },
    "has no value: the store answered 503",
  ],
])("an external gate that %s says so", (_, change, text) => {
  expect(valueText(value(change))).toBe(text);
});

type Result = RolloutDetail["gates"][number];
const ended = (change: Partial<Result>): Result => ({
  batch: 0,
  outcome: "passed",
  at: inMinutes(-1),
  requests: 100,
  serverErrors: 0,
  rejections: 0,
  ...change,
});

/** Returns what the gate of a batch says, and the text of each line of it. */
function gateOf(rollout: RolloutDetail, batch = 0): string {
  const { container } = render(<BatchGate rollout={rollout} batch={batch} />);
  return [...container.querySelectorAll("p, .none")].map(textOf).join(" | ");
}

/** Returns the canary batch with its gate closed. */
function closed(change: Partial<RolloutDetail>): RolloutDetail {
  const { plan } = rolloutOf();
  return rolloutOf({ plan: plan.map((batch) => omit(batch, "gateEndsAt")), ...change });
}

describe("the gate of a batch", () => {
  test.each<[string, RolloutDetail, number, string]>([
    ["that was not sent", rolloutOf(), 1, "Not dispatched"],
    ["whose Nodes still answer", closed({}), 0, "Opens once every Node answered"],
    ["of a strategy without any", closed({ strategy: "all-at-once" }), 0, "None in this strategy"],
    ["of a Rollout that ended before it", closed({ state: "rolled-back" }), 0, "Not decided"],
    ["of a Rollout that goes back", closed({ revert: { at: inMinutes(-1) } }), 0, "Not decided"],
    ["that is not in the plan", closed({}), 7, "Not dispatched"],
    ["that passed", closed({ gates: [ended({})] }), 0, "Passed"],
    [
      "that failed",
      closed({
        gates: [
          ended({
            outcome: "failed",
            reason: "5xx rose from 0.1% to 2.5%",
            external: [value({ value: "0.7", holds: false }), value({ name: "apdex", value: "1" })],
          }),
        ],
      }),
      0,
      "Failed 5xx rose from 0.1% to 2.5%. | checkout-errors is 0.7, which does not hold",
    ],
    [
      "that an operator waived after it had no value",
      closed({
        gates: [
          ended({ outcome: "no-value", reason: "external gate checkout-errors has no value" }),
          ended({ outcome: "waived", at: inMinutes(0) }),
          ended({ batch: 1, outcome: "thin" }),
        ],
      }),
      0,
      "No value External gate checkout-errors has no value. | Waived by an operator",
    ],
    [
      "that saw too few requests",
      closed({ gates: [ended({ outcome: "thin", reason: "12 requests of 100" })] }),
      0,
      "Too few requests to tell 12 requests of 100.",
    ],
  ])("%s", (_, rollout, batch, text) => {
    expect(gateOf(rollout, batch)).toBe(text);
  });

  test("that runs says until when and what the external gates measure", () => {
    const rollout = rolloutOf({
      waitsFor: { external: [value({ value: "0.2" }), value({ name: "apdex", holds: false })] },
    });
    renderWith(<BatchGate rollout={rollout} batch={0} />);
    const lines = [...document.querySelectorAll("p")].map(textOf);
    expect(lines).toEqual([
      "Until 2026-12-22 14:05:00 in 5 min",
      "checkout-errors is 0.2, which holds",
      "apdex has no value yet",
    ]);
    expect(screen.queryByText("Not dispatched")).toBeNull();
  });
});

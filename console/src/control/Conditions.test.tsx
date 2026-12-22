// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render, screen } from "@testing-library/react";
import { expect, test } from "vitest";
import type { Condition } from "../api/schema.gen";
import { programmed } from "../test/fleet";
import { textOf } from "../test/render";
import { Conditions, ConditionsSummary } from "./Conditions";

/** Returns each line with the tone of its badge. */
const lines = () =>
  screen
    .getAllByRole("listitem")
    .map((item) => [item.querySelector(".badge")?.className.replace("badge ", ""), textOf(item)]);

test("conditions that hold need no reason", () => {
  render(<Conditions conditions={programmed} />);
  expect(lines()).toEqual([
    ["ok", "Accepted"],
    ["ok", "References resolved"],
    ["ok", "Programmed"],
  ]);
});

test("a refused change says why, and what depends on it is neither good nor bad", () => {
  const conditions: Condition[] = [
    {
      type: "Accepted",
      status: "False",
      reason: "InvalidSpec",
      message: "RZ-CFG-003 at spec.timeout: not a duration",
    },
    { type: "ResolvedRefs", status: "Unknown", reason: "NotChecked" },
    { type: "Programmed", status: "False", reason: "RolloutPending", message: "no Revision yet" },
  ];
  render(<Conditions conditions={conditions} />);
  expect(lines()).toEqual([
    ["bad", "Not accepted InvalidSpec RZ-CFG-003 at spec.timeout: not a duration."],
    ["neutral", "References not checked NotChecked"],
    ["info", "Not programmed RolloutPending No Revision yet."],
  ]);
});

test.each<[string, string]>([
  ["RolloutPending", "info"],
  ["RolloutPaused", "warn"],
  ["NodeNack", "bad"],
  ["RolledBack", "bad"],
  ["RolloutFailed", "bad"],
])("not being programmed for %s is %s", (reason, tone) => {
  render(<Conditions conditions={[{ type: "Programmed", status: "False", reason }]} />);
  expect(lines()).toEqual([[tone, `Not programmed ${reason}`]]);
});

const [accepted, resolved] = programmed.slice(0, 2);

/** The conditions of a change that does not run everywhere. */
const waiting = (reason: string): (Condition | undefined)[] => [
  accepted,
  resolved,
  { type: "Programmed", status: "False", reason },
];

test.each<[string, readonly (Condition | undefined)[], string, string]>([
  ["that the change runs everywhere", programmed, "ok", "Programmed"],
  ["that its Rollouts are not done", waiting("RolloutPending"), "info", "Not programmed yet"],
  ["that one is paused", waiting("RolloutPaused"), "warn", "Rollout paused"],
  ["that a Node refuses it", waiting("NodeNack"), "bad", "Refused by a Node"],
  ["that a Cluster went back", waiting("RolledBack"), "bad", "Rolled back"],
  ["that a Rollout failed", waiting("RolloutFailed"), "bad", "Rollout failed"],
  ["a reason it does not know as what does not hold", waiting("New"), "bad", "Not programmed"],
  [
    "only the first that does not hold, as the others wait for it",
    [
      { type: "Accepted", status: "False", reason: "InvalidSpec" },
      { type: "ResolvedRefs", status: "Unknown", reason: "NotChecked" },
      { type: "Programmed", status: "False", reason: "RolloutPending" },
    ],
    "bad",
    "Not accepted",
  ],
])("a summary says %s", (_, conditions, tone, want) => {
  const { container } = render(
    <ConditionsSummary conditions={conditions.filter((one) => one !== undefined)} />,
  );
  expect(textOf(container)).toBe(want);
  expect(container.querySelector(".badge")?.className).toBe(`badge ${tone}`);
});

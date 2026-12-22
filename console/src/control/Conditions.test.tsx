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

test("a summary names what does not hold, or that the change runs everywhere", () => {
  const { rerender } = render(<ConditionsSummary conditions={programmed} />);
  expect(screen.queryByRole("list")).toBeNull();
  screen.getByText("Programmed");
  const paused = { type: "Programmed", status: "False", reason: "RolloutPaused" } as const;
  rerender(<ConditionsSummary conditions={[...programmed.slice(0, 2), paused]} />);
  expect(lines()).toEqual([["warn", "Not programmed"]]);
});

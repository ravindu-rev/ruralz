// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render, screen } from "@testing-library/react";
import { userEvent } from "@testing-library/user-event";
import { expect, test } from "vitest";
import { rowsOf } from "../test/render";
import { LineDiff } from "./LineDiff";

/** Renders the diff of two texts and returns its rows. */
function rows(before: string, after: string): string[][] {
  render(<LineDiff name="routes.yaml" before={before} after={after} />);
  return rowsOf(screen.getByRole("table", { name: "Changes of routes.yaml" }));
}

test("changed lines have their numbers and signs, and those far from them are left out", () => {
  const before = ["1", "2", "3", "4", "5", "6", "old", "8", "9", "10", "11", "12", ""].join("\n");
  const after = before.replace("old", "new\nmore");
  expect(rows(before, after)).toEqual([
    ["3 lines without a change"],
    ["4", "4", "4"],
    ["5", "5", "5"],
    ["6", "6", "6"],
    ["7", "", "- Removed old"],
    ["", "7", "+ Added new"],
    ["", "8", "+ Added more"],
    ["8", "9", "8"],
    ["9", "10", "9"],
    ["10", "11", "10"],
    ["2 lines without a change"],
  ]);
});

test("a new file has only added lines and a deleted one only removed ones", () => {
  expect(rows("", "a\nb\n")).toEqual([
    ["", "1", "+ Added a"],
    ["", "2", "+ Added b"],
  ]);
});

test("a deleted file has only removed lines", () => {
  expect(rows("a\n", "")).toEqual([["1", "", "- Removed a"]]);
});

test("a line end that comes or goes is a change of its own", () => {
  expect(rows("a\n", "a")).toEqual([
    ["1", "1", "a"],
    ["", "2", "+ Added \\ No newline at the end of the file"],
  ]);
});

test("characters that hide are shown by their codes", () => {
  expect(rows("a\n", "a\u202e\n")).toEqual([
    ["1", "", "- Removed a"],
    ["", "1", "+ Added a\\u202e"],
  ]);
});

test("a long diff is shown in parts", async () => {
  const lines = Array.from({ length: 130 }, (_, index) => `${index}\n`).join("");
  expect(rows("", lines)).toHaveLength(100);
  await userEvent.click(screen.getByRole("button", { name: "Show more" }));
  expect(rowsOf(screen.getByRole("table"))).toHaveLength(130);
});

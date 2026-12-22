// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import {
  durationText,
  fromLocalInput,
  localText,
  relativeText,
  toLocalInput,
  utcText,
} from "./timeText";

const [second, minute, hour, day] = [1_000, 60_000, 3_600_000, 86_400_000];

test("localText is the time in the browser's zone", () => {
  expect(localText(new Date(2026, 0, 2, 3, 4, 5).getTime())).toBe("2026-01-02 03:04:05");
  expect(localText(Number.NaN)).toBe("");
});

test("utcText is the time in UTC", () => {
  expect(utcText(Date.UTC(2026, 0, 2, 3, 4, 5, 999))).toBe("2026-01-02 03:04:05 UTC");
  expect(utcText(Number.NaN)).toBe("");
});

test.each([
  [0, "0 s"],
  [999, "0 s"],
  [59 * second, "59 s"],
  [2 * minute - 1, "1 min"],
  [hour, "1 h"],
  [day - 1, "23 h"],
  [day, "1 day"],
  [2 * day, "2 days"],
  [400 * day, "400 days"],
])("durationText(%i) is %s", (length, want) => {
  expect(durationText(length)).toBe(want);
});

test.each([
  [0, "just now"],
  [-9_999, "just now"],
  [9_999, "just now"],
  [-10 * second, "10 s ago"],
  [-3 * hour, "3 h ago"],
  [30 * day, "in 30 days"],
])("relativeText of %i ms from now is %s", (distance, want) => {
  expect(relativeText(1_000_000 + distance, 1_000_000)).toBe(want);
});

test("a datetime-local control's value is in the browser's zone", () => {
  const at = new Date(2026, 11, 22, 14, 5);
  expect(fromLocalInput("2026-12-22T14:05")).toBe(at.toISOString());
  expect(toLocalInput(at.toISOString())).toBe("2026-12-22T14:05");
  expect(fromLocalInput("")).toBe("");
  expect(fromLocalInput("tomorrow")).toBe("");
  expect(toLocalInput("")).toBe("");
});

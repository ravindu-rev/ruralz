// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import { countText, numberText, overText, shareText, sizeText } from "./count";

test("a number has its thousands apart", () => {
  expect([0, 999, 20_000, 1_234_567].map(numberText)).toEqual(["0", "999", "20,000", "1,234,567"]);
});

test("a count has its noun", () => {
  expect(countText(1, "replica")).toBe("1 replica");
  expect(countText(0, "replica")).toBe("0 replicas");
  expect(countText(2_000, "batch", "batches")).toBe("2,000 batches");
});

test.each([
  [9 * 1024 ** 2, "9.0 MiB"],
  [8 * 1024 ** 2 + 1, "slightly more"],
])("a size of %i bytes over a limit of 8 MiB is %j", (bytes, want) => {
  expect(overText(bytes, 8 * 1024 ** 2)).toBe(want);
});

test("a count has its share of all, which nothing has of nothing", () => {
  expect(shareText(12, 12_000)).toBe("12 (0.10%)");
  expect(shareText(1_500, 3_000)).toBe("1,500 (50.00%)");
  expect(shareText(0, 0)).toBe("0");
});

test("a size is in the unit that suits it", () => {
  expect([1, 1023, 1024, 1536, 10_240, 5 * 1024 ** 2, 3 * 1024 ** 3].map(sizeText)).toEqual([
    "1 byte",
    "1,023 bytes",
    "1.0 KiB",
    "1.5 KiB",
    "10 KiB",
    "5.0 MiB",
    "3.0 GiB",
  ]);
});

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import { countText, numberText, sizeText } from "./count";

test("a number has its thousands apart", () => {
  expect([0, 999, 20_000, 1_234_567].map(numberText)).toEqual(["0", "999", "20,000", "1,234,567"]);
});

test("a count has its noun", () => {
  expect(countText(1, "replica")).toBe("1 replica");
  expect(countText(0, "replica")).toBe("0 replicas");
  expect(countText(2_000, "batch", "batches")).toBe("2,000 batches");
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

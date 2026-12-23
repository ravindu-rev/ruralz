// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import { prefixOf } from "./find";

test.each<[string, string, string | undefined]>([
  ["the display form", "rev-0123456789ab", "0123456789ab"],
  ["its digits alone", "0123456789ab", "0123456789ab"],
  ["the digest", `sha256:0123456789ab${"c".repeat(52)}`, "0123456789ab"],
  ["the digest without its algorithm", `0123456789ab${"c".repeat(52)}`, "0123456789ab"],
  ["capitals and spaces around it", " REV-0123456789AB ", "0123456789ab"],
  ["nothing", "", undefined],
  ["a name that is not whole yet", "rev-0123456789a", undefined],
  ["too many digits for a name", "rev-0123456789abc", undefined],
  ["another algorithm", `sha512:0123456789ab${"c".repeat(52)}`, undefined],
  ["another text", "rev-geoblocking", undefined],
])("a Revision is found by %s", (_, text, want) => {
  expect(prefixOf(text)).toBe(want);
});

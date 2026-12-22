// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import { listText } from "./list";

test.each<[readonly string[], string]>([
  [[], ""],
  [["dev"], "dev"],
  [["dev", "staging"], "dev and staging"],
  [["dev", "staging", "prod"], "dev, staging and prod"],
])("%j is told as a list", (items, want) => {
  expect(listText(items)).toBe(want);
});

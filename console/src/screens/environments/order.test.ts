// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import { environmentOf } from "../../test/fleet";
import { chainOf } from "./order";

/** Returns an Environment that promotes from another one. */
const after = (name: string, from: string) =>
  environmentOf(name, { spec: { promotion: { from } } });

test.each([
  [
    "each Environment stands under the one it promotes from",
    [after("prod", "staging"), after("staging", "dev"), environmentOf("dev")],
    ["dev 0", "staging 1", "prod 2"],
  ],
  [
    "several may promote from one, by name",
    [after("us", "dev"), after("eu", "dev"), environmentOf("dev"), environmentOf("alpha")],
    ["alpha 0", "dev 0", "eu 1", "us 1"],
  ],
  [
    "one whose predecessor the user does not see comes first",
    [after("prod", "staging"), after("eu", "prod")],
    ["prod 0", "eu 1"],
  ],
  [
    "a circle, which two reads may make, hides nobody",
    [after("a", "b"), after("b", "a"), after("c", "c")],
    ["c 0", "a 0", "b 1"],
  ],
  ["there may be none", [], []],
])("%s", (_, environments, want) => {
  expect(
    chainOf(environments).map(({ environment, depth }) => `${environment.name} ${depth}`),
  ).toEqual(want);
});

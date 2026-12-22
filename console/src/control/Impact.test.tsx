// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render } from "@testing-library/react";
import { expect, test } from "vitest";
import type { Impact as Changed } from "../api/schema.gen";
import { textOf } from "../test/render";
import { Impact } from "./Impact";

const none: Changed = { impacts: [], grantsCapability: false, unknown: false };

test.each<[string, Partial<Changed>, string, string[]]>([
  ["nothing", {}, "None", []],
  ["some classes", { impacts: ["routing", "traffic"] }, "routing, traffic", []],
  [
    "security, which stands out before the rest",
    { impacts: ["plugin", "security", "traffic"] },
    "security plugin, traffic",
    ["security"],
  ],
  [
    "a Capability, which stands out too",
    { impacts: ["plugin"], grantsCapability: true },
    "grants a Capability plugin",
    ["grants a Capability"],
  ],
  [
    "what nobody can tell",
    { unknown: true },
    "Unknown as one of the two Revisions fails the checks of this release",
    ["Unknown"],
  ],
])("the impact shows %s", (_, change, want, standing) => {
  const { container } = render(<Impact impact={{ ...none, ...change }} />);
  expect(textOf(container)).toBe(want);
  expect([...container.querySelectorAll(".badge.warn")].map(textOf)).toEqual(standing);
});

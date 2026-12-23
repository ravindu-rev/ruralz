// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import {
  chainText,
  diffOf,
  fieldText,
  summaryText,
  type Diff,
  type EffectiveChange,
  type FieldChange,
} from "./diff";

/** Returns a diff that changes nothing, with what a test counts in its summary. */
function counted(summary: Partial<Diff["summary"]>): Diff {
  const zero = { changed: 0, added: 0, removed: 0, modified: 0, routeChainsChanged: 0, impact: [] };
  return {
    format: "ruralz.diff.v1",
    resources: [],
    effective: [],
    summary: { ...zero, ...summary },
  };
}

test("only a format that is known is read", () => {
  const diff = counted({});
  expect(diffOf({ ...diff })).toEqual(diff);
  expect(diffOf({ ...diff, format: "ruralz.diff.v2" })).toBeUndefined();
  expect(diffOf({})).toBeUndefined();
});

test.each<[Partial<Diff["summary"]>, string]>([
  [{}, "No resource changed."],
  [{ changed: 1, added: 1 }, "1 resource changed: 1 added."],
  [
    { changed: 5, added: 1, removed: 1, modified: 3, routeChainsChanged: 1 },
    "5 resources changed: 1 added, 1 removed, 3 modified. 1 Route chain changed.",
  ],
  [
    { changed: 1, modified: 1, routeChainsChanged: 240 },
    "1 resource changed: 1 modified. 240 Route chains changed.",
  ],
])("%j is counted", (summary, want) => {
  expect(summaryText(counted(summary))).toBe(want);
});

// The operations of the example under "Diff semantics" of the configuration model, and what the
// example leaves out.
test.each<[FieldChange, string]>([
  [{ op: "replace", path: ["spec", "timeout"], from: "5s", to: "4s" }, "spec.timeout: 5s -> 4s"],
  [
    {
      op: "add",
      path: ["spec", "policies", { name: "ratelimit-orders" }],
      to: { name: "ratelimit-orders" },
    },
    "spec.policies[name=ratelimit-orders]",
  ],
  [
    {
      op: "add",
      path: ["spec", "policies", { name: "waf" }],
      to: { name: "waf", overridable: false },
    },
    'spec.policies[name=waf]: {"name":"waf","overridable":false}',
  ],
  [
    {
      op: "remove",
      path: ["spec", "capabilities", { item: "response.send" }],
      from: "response.send",
    },
    "spec.capabilities[item=response.send]",
  ],
  [{ op: "remove", path: ["spec", "retries"], from: 3 }, "spec.retries: 3"],
  [
    { op: "move", path: ["spec", "candidates", { name: "primary" }], from: 1, to: 0 },
    "spec.candidates[name=primary]: position 2 -> 1",
  ],
  [{ op: "add", path: ["spec", "hosts", { name: "a" }], to: "a" }, "spec.hosts[name=a]: a"],
  [{ op: "add", path: [], to: true }, ": true"],
])("%j is written as ruralz bundle diff writes it", (change, want) => {
  expect(fieldText(change)).toBe(want);
});

test("a chain's change names the Filter class and the Policy before it", () => {
  const change: EffectiveChange = {
    route: "orders-summary",
    phase: "onRequestHeaders",
    op: "add",
    policy: "ratelimit-orders",
    filterClass: "admission",
  };
  expect(chainText(change)).toBe("ratelimit-orders (admission, first)");
  expect(chainText({ ...change, after: "ratelimit-global" })).toBe(
    "ratelimit-orders (admission, after ratelimit-global)",
  );
});

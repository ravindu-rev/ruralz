// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { screen, within } from "@testing-library/react";
import { expect, test } from "vitest";
import { renderWith, rowsOf, textOf } from "../test/render";
import { DiffView } from "./DiffView";

/** The example under "Diff semantics" of the configuration model, with a leg of its own. */
const document = {
  format: "ruralz.diff.v1",
  from: { revision: "rev-91afbfc3f53a", digest: `sha256:91afbfc3f53a${"0".repeat(52)}` },
  to: { revision: "rev-0d2d8e396759", digest: `sha256:0d2d8e396759${"0".repeat(52)}` },
  environment: "prod",
  resources: [
    {
      kind: "Route",
      name: "orders-summary",
      change: "modified",
      source: "routes/orders-summary.yaml",
      impact: ["traffic"],
      ops: [
        { op: "replace", path: ["spec", "timeout"], from: "5s", to: "4s" },
        {
          op: "add",
          path: ["spec", "policies", { name: "ratelimit-orders" }],
          to: { name: "ratelimit-orders" },
        },
      ],
    },
    {
      kind: "Plugin",
      name: "geo-block",
      change: "modified",
      impact: ["plugin", "security"],
      flags: ["capabilityGrant"],
      ops: [
        {
          op: "add",
          path: ["spec", "capabilities", { item: "response.send" }],
          to: "response.send",
        },
      ],
    },
    { kind: "Policy", name: "ratelimit-orders", change: "added", impact: ["traffic"] },
    { kind: "Upstream", name: "legacy", change: "removed", impact: [] },
  ],
  effective: [
    {
      route: "orders-summary",
      phase: "onRequestHeaders",
      op: "add",
      policy: "ratelimit-orders",
      filterClass: "admission",
      after: "ratelimit-global",
    },
    {
      route: "orders-summary",
      phase: "onUpstreamRequest",
      leg: "inventory",
      op: "remove",
      policy: "upstream-oauth",
      filterClass: "upstream-auth",
    },
  ],
  summary: {
    changed: 4,
    added: 1,
    removed: 1,
    modified: 2,
    routeChainsChanged: 1,
    impact: ["plugin", "security", "traffic"],
  },
};

test("a diff shows its sum, each resource with its fields, and the Filter Chains", () => {
  renderWith(<DiffView document={document} />);
  screen.getByText("4 resources changed: 1 added, 1 removed, 2 modified. 1 Route chain changed.");
  screen.getByText(
    (_, element) =>
      element?.tagName === "P" &&
      textOf(element) === "Impact: security grants a Capability plugin, traffic",
  );
  const resources = within(screen.getByRole("list", { name: "Changed resources" }));
  expect(
    [...resources.getAllByRole("listitem")]
      .filter((item) => item.querySelector(".finding") !== null)
      .map((item) => [...item.querySelectorAll("p, .change")].map(textOf)),
  ).toEqual([
    [
      "Modified Route orders-summary routes/orders-summary.yaml Impact: traffic",
      "~Changed spec.timeout: 5s -> 4s",
      "+Added spec.policies[name=ratelimit-orders]",
    ],
    [
      "Modified Plugin geo-block Impact: security grants a Capability plugin",
      "+Added spec.capabilities[item=response.send]",
    ],
    ["Added Policy ratelimit-orders Impact: traffic"],
    ["Removed Upstream legacy Impact: None"],
  ]);
  expect(rowsOf(screen.getByRole("table", { name: "Changes of the Filter Chains" }))).toEqual([
    [
      "orders-summary",
      "onRequestHeaders",
      "+Added ratelimit-orders (admission, after ratelimit-global)",
    ],
    [
      "orders-summary",
      "onUpstreamRequest of leg inventory",
      "-Removed upstream-oauth (upstream-auth, first)",
    ],
  ]);
});

test("two equal Revisions have no list", () => {
  const summary = {
    changed: 0,
    added: 0,
    removed: 0,
    modified: 0,
    routeChainsChanged: 0,
    impact: [],
  };
  renderWith(<DiffView document={{ ...document, resources: [], effective: [], summary }} />);
  screen.getByText("No resource changed.");
  expect(screen.queryByRole("list")).toBeNull();
  expect(screen.queryByRole("table")).toBeNull();
});

test("a diff with hundreds of changes is shown in parts", async () => {
  const many = <T,>(count: number, make: (index: number) => T) =>
    Array.from({ length: count }, (_, index) => make(index));
  const [route, chain] = [document.resources[0], document.effective[0]];
  const { user } = renderWith(
    <DiffView
      document={{
        ...document,
        resources: many(120, (index) => ({ ...route, name: `route-${index}`, ops: [] })),
        effective: many(150, (index) => ({ ...chain, route: `route-${index}` })),
      }}
    />,
  );
  const table = screen.getByRole("table", { name: "Changes of the Filter Chains" });
  const list = screen.getByRole("list", { name: "Changed resources" });
  expect([within(list).getAllByRole("listitem").length, rowsOf(table).length]).toEqual([100, 100]);
  for (const button of screen.getAllByRole("button", { name: "Show more" })) {
    await user.click(button);
  }
  expect([within(list).getAllByRole("listitem").length, rowsOf(table).length]).toEqual([120, 150]);
});

test("a format of another release is named as such", () => {
  renderWith(<DiffView document={{ format: "ruralz.diff.v9" }} />);
  screen.getByText(
    "This diff is in a format of another release, which this Ruralz Console does not show.",
  );
});

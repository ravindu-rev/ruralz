// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import { nodesText, quarantineText, readinessText } from "./nodes";

test.each<[string, Parameters<typeof quarantineText>[0], string]>([
  [
    "what Ruralz Control found",
    { reason: "nack", detail: "it refused the Revision with RZ-CFG-010" },
    "it refused the Revision with RZ-CFG-010",
  ],
  ["its reason alone", { reason: "tampering" }, "its configuration does not match its digest"],
  ["who did it", { reason: "operator", by: "bo" }, "operator bo quarantined it"],
  [
    "what the operator said",
    { reason: "operator", detail: "disk full", by: "bo" },
    "operator bo quarantined it: disk full",
  ],
  [
    "that an operator did it where nobody names them",
    { reason: "operator", detail: "disk full" },
    "an operator quarantined it: disk full",
  ],
])("a quarantine tells %s", (_, quarantine, text) => {
  expect(quarantineText(quarantine)).toBe(text);
});

test("a Node is ready only while it is connected", () => {
  expect(readinessText({ connected: true, ready: true })).toBe("Connected and ready");
  expect(readinessText({ connected: true, ready: false })).toBe("Connected, not ready");
  expect(readinessText({ connected: false, ready: true })).toBe("Not connected");
  expect(readinessText({ connected: true, ready: false, draining: true })).toBe(
    "Connected, draining",
  );
});

test("a Cluster tells how many of its counted Nodes are connected", () => {
  expect(nodesText({ connected: 3, nodeCount: 4 })).toBe("3 of 4 connected");
  expect(nodesText({ connected: 1_200, nodeCount: 1_200 })).toBe("1,200 of 1,200 connected");
  // The published count takes in a new Node only once that stayed for a while.
  expect(nodesText({ connected: 5, nodeCount: 4 })).toBe("5 connected, 4 counted so far");
  expect(nodesText({ connected: 5 })).toBe("5 connected, count not published yet");
});

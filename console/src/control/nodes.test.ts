// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import { quarantineText, readinessText } from "./nodes";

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

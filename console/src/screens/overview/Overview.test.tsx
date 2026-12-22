// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen, within } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import type { Grant } from "../../api/schema.gen";
import { healthEvery } from "../../control/health";
import { global, healthOf } from "../../test/data";
import { renderWith, rowsOf } from "../../test/render";
import { FakeServer, refuse } from "../../test/server";
import { Overview } from "./Overview";

/** Renders Overview for a user with some grants, over three replicas that are well. */
function overview(grants: readonly Grant[]) {
  const server = new FakeServer().signIn("ann", grants);
  return renderWith(
    <Overview />,
    server.on("replicas.health", () => healthOf(["a", "b", "c"])),
  );
}

test("a viewer sees the replicas' health, the Control Store version and where there is more", async () => {
  overview([global("viewer")]);
  await screen.findByText("All 3 voters report to the leader with its process configuration.");
  const section = within(
    screen.getByRole("heading", { name: "Ruralz Control" }).closest("section") ?? document.body,
  );
  expect(rowsOf(section.getByRole("table", { name: "Replicas" })).map(([name]) => name)).toEqual([
    "control-a",
    "control-b",
    "control-c",
  ]);
  expect(section.getByText("Control Store version").nextElementSibling?.textContent).toBe("0.2");
  const more = section.getByRole("link", { name: "Replicas in Settings" });
  expect(more.getAttribute("href")).toBe("/console/settings/replicas");
});

test("the health is read again every 10 seconds", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const { server } = overview([global("viewer")]);
  await screen.findByText(/^All 3 voters report/);
  server.on("replicas.health", () => refuse(503, "RZ-CP-004", "no leader"));
  await act(() => vi.advanceTimersByTimeAsync(healthEvery));
  await screen.findByText(/^No replica leads, so nobody can sign in/);
  expect(screen.queryByRole("table")).toBeNull();
  server.on("replicas.health", () => healthOf(["a", "b"]));
  await act(() => vi.advanceTimersByTimeAsync(healthEvery));
  await screen.findByText(/^All 2 voters report/);
});

test.each<[string, readonly Grant[], string]>([
  ["no role", [], "Your account has no role yet. An admin binds roles under Access."],
  [
    "a role that reads nothing of it",
    [global("auditor")],
    "Your roles show nothing here. The navigation leads to what they allow.",
  ],
])("a user with %s reads why it is empty", (_, grants, text) => {
  const { server } = overview(grants);
  screen.getByText(text);
  expect(server.calls).toEqual([]);
});

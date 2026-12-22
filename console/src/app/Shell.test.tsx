// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen, within } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import type { Grant } from "../api/schema.gen";
import { inMinutes, now } from "../test/browser";
import { global, healthOf } from "../test/data";
import { openConsole, textOf } from "../test/render";
import { FakeServer, refuse } from "../test/server";
import { Page } from "../ui/Page";
import { localText } from "../ui/timeText";
import { idleLimit } from "./activity";
import type { Screen } from "./screen";

/** Opens the Console as ann with some grants. */
async function opened(path: string, grants: readonly Grant[], shown?: readonly Screen[]) {
  const server = new FakeServer()
    .signIn("ann", grants)
    .on("replicas.health", () => healthOf(["a", "b", "c"]))
    .on("audit.list", () => ({ entries: [] }))
    .on("access.get", () => ({ users: [], bindings: [], tokens: [], signingKeys: [] }));
  const page = openConsole(path, server, shown);
  await screen.findByRole("navigation", { name: "Screens" });
  return page;
}

/** Returns the title that the page shows. */
const title = () => textOf(screen.getByRole("heading", { level: 1 }));

describe("the navigation", () => {
  test.each<[string, readonly Grant[], string]>([
    ["a user without a role", [], "Overview"],
    [
      "a viewer",
      [global("viewer")],
      "Overview Delivery Environments Revisions Rollouts Bundle editor Fleet Clusters Nodes Drift Plugins Operations Settings",
    ],
    [
      "a viewer of one Cluster",
      [{ role: "viewer", scope: { kind: "cluster", name: "prod-eu" } }],
      "Overview Delivery Environments Revisions Rollouts Bundle editor Fleet Clusters Nodes Drift Plugins",
    ],
    ["an auditor", [global("auditor")], "Overview Security Audit log"],
    [
      "an operator",
      [global("operator")],
      "Overview Delivery Environments Revisions Rollouts Bundle editor Fleet Clusters Nodes Drift Plugins Operations Settings",
    ],
    [
      "an admin",
      [global("admin")],
      "Overview Delivery Environments Revisions Rollouts Bundle editor Fleet Clusters Nodes Drift Plugins Security Revocations Access Audit log Operations Settings",
    ],
  ])("of %s has only what their roles read", async (_, grants, want) => {
    await opened("/", grants);
    const navigation = screen.getByRole("navigation", { name: "Screens" });
    const entries = navigation.querySelectorAll("h2, a");
    expect([...entries].map(textOf).join(" ")).toBe(want);
  });

  test("names the screen that is shown and moves to another, announced by its heading", async () => {
    const { user } = await opened("/", [global("admin")]);
    const navigation = within(screen.getByRole("navigation", { name: "Screens" }));
    navigation.getByRole("link", { name: "Overview", current: "page" });
    await user.click(navigation.getByRole("link", { name: "Audit log" }));
    expect(title()).toBe("Audit log");
    expect(document.title).toBe("Audit log - Ruralz Console");
    expect(document.activeElement).toBe(screen.getByRole("heading", { level: 1 }));
    navigation.getByRole("link", { name: "Audit log", current: "page" });
    navigation.getByRole("link", { name: "Overview", current: false });
  });

  test("opens from a button in a narrow window and closes with a move", async () => {
    const { user } = await opened("/", [global("viewer")]);
    const menu = screen.getByRole("button", { name: "Menu", expanded: false });
    expect(menu.getAttribute("aria-controls")).toBe("screens");
    await user.click(menu);
    screen.getByRole("button", { name: "Menu", expanded: true });
    const navigation = within(screen.getByRole("navigation", { name: "Screens" }));
    await user.click(navigation.getByRole("link", { name: "Settings" }));
    screen.getByRole("button", { name: "Menu", expanded: false });
  });

  test("can be skipped", async () => {
    await opened("/", [global("viewer")]);
    const skip = screen.getByRole("link", { name: "Skip to the content" });
    expect(skip.getAttribute("href")).toBe(`#${screen.getByRole("main").id}`);
  });
});

describe("an address", () => {
  test("of a screen the user may not see names the role it needs", async () => {
    const { server } = await opened("/access/users", [global("viewer")]);
    expect(title()).toBe("Access");
    screen.getByText("Needs the admin role, bound globally. An admin binds roles under Access.");
    expect(server.inputs("access.get")).toEqual([]);
  });

  test("without a screen leads to Overview", async () => {
    const { user } = await opened("/nowhere", [global("viewer")]);
    expect(title()).toBe("Nothing here");
    await user.click(within(screen.getByRole("main")).getByRole("link", { name: "Overview" }));
    expect(title()).toBe("Overview");
  });

  test("of a screen's part that does not exist leads to the screen", async () => {
    const { user } = await opened("/settings/nowhere", [global("viewer")]);
    expect(title()).toBe("Settings");
    const main = within(screen.getByRole("main"));
    await user.click(main.getByRole("link", { name: "Settings" }));
    main.getByRole("link", { name: "Replicas", current: "page" });
  });
});

test("a defect of one screen leaves the others", async () => {
  vi.spyOn(console, "error").mockImplementation(() => undefined);
  const { user } = await opened(
    "/",
    [],
    [
      {
        path: "",
        title: "Broken",
        reads: [],
        Component: () => {
          throw new Error("cannot read x");
        },
      },
      { path: "other", title: "Other", reads: [], Component: () => <p>All is well.</p> },
    ],
  );
  expect(textOf(screen.getByRole("alert"))).toContain("cannot read x");
  await user.click(screen.getByRole("link", { name: "Other" }));
  screen.getByText("All is well.");
});

describe("the account", () => {
  test("tells the user, the roles and the session's end", async () => {
    const { user } = await opened("/", [
      global("viewer"),
      { role: "operator", scope: { kind: "environment", name: "prod" } },
    ]);
    expect(screen.queryByRole("group", { name: "Your account" })).toBeNull();
    await user.click(screen.getByRole("button", { name: "ann" }));
    const account = screen.getByRole("group", { name: "Your account" });
    expect(within(account).getAllByRole("definition").map(textOf)).toEqual([
      "ann",
      "viewer (global)operator (Environment prod)",
      `${localText(now + 8 * 3_600_000)} in 8 h`,
    ]);
  });

  test("tells a user without a role so", async () => {
    const { user } = await opened("/", []);
    await user.click(screen.getByRole("button", { name: "ann" }));
    const account = screen.getByRole("group", { name: "Your account" });
    expect(within(account).getAllByRole("definition").map(textOf)[1]).toBe("None");
  });

  test("stays signed in when signing out fails, and says so", async () => {
    const { user, server } = await opened("/", [global("viewer")]);
    server.on("session.delete", () => refuse(503, "RZ-CP-004", "no leader"));
    await user.click(screen.getByRole("button", { name: "ann" }));
    await user.click(screen.getByRole("button", { name: "Sign out" }));
    await screen.findByText("You are still signed in. No leader.");
    await user.click(screen.getByRole("button", { name: "Dismiss this message" }));
    expect(screen.queryByText("You are still signed in. No leader.")).toBeNull();
    screen.getByRole("button", { name: "Sign out" });
  });
});

test("the last 10 minutes of a session are told", async () => {
  const { server, services } = await opened("/", [global("viewer")]);
  const warning = `Your session ends at ${localText(now + 10 * 60_000)}. Finish what you are doing, then sign out and in again.`;
  expect(screen.queryByText(warning)).toBeNull();
  if (server.principal !== undefined) {
    server.principal = { ...server.principal, expires: inMinutes(10) };
  }
  act(services.session.refresh);
  await screen.findByText(warning);
});

/** A screen that reads nothing, for the tests in which half an hour passes. */
const still: Screen = {
  path: "",
  title: "Still",
  reads: [],
  Component: () => <Page title="Still">Nothing moves here.</Page>,
};

test("a user without input is warned, and any input keeps the session", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true, now });
  const { user, server } = await opened("/", [global("viewer")], [still]);
  await act(() => vi.advanceTimersByTimeAsync(idleLimit - 90_000));
  const dialog = await screen.findByRole("dialog", { name: "Are you still there?" });
  within(dialog).getByText(
    /^There was no input for 28 minutes\. You will be signed out in 1 min\.$/,
  );
  await user.click(within(dialog).getByRole("button", { name: "Stay signed in" }));
  expect(screen.queryByRole("dialog")).toBeNull();
  await act(() => vi.advanceTimersByTimeAsync(idleLimit - 180_000));
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(server.inputs("session.delete")).toEqual([]);
});

test("a user who left is signed out", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true, now });
  const { server } = await opened("/", [global("viewer")], [still]);
  await act(() => vi.advanceTimersByTimeAsync(idleLimit));
  await screen.findByText(/^You were signed out after 30 minutes without input\./);
  expect(server.principal).toBeUndefined();
});

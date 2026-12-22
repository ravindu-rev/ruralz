// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { screen } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import { global, healthOf } from "../test/data";
import { openConsole, textOf, type Rendered } from "../test/render";
import { FakeServer, refuse } from "../test/server";

/** Returns a server on which ann, a viewer, can sign in. */
function control(): FakeServer {
  const server = new FakeServer().on("replicas.health", () => healthOf(["a", "b", "c"]));
  return server.on("session.create", ({ body: { user, password } }) => {
    if (password !== "correct horse battery") {
      return refuse(401, "RZ-CP-026", "sign-in failed");
    }
    server.signIn(user, [global("viewer")]);
    return { user, expires: server.principal?.expires ?? "" };
  });
}

/** Fills the form in and submits it. */
async function signIn({ user }: Rendered, name: string, password: string, code: string) {
  await user.type(screen.getByLabelText("User"), name);
  await user.type(screen.getByLabelText("Password"), password);
  await user.type(screen.getByLabelText("Code"), `${code}{Enter}`);
}

describe("signing in", () => {
  test("goes on at the address that was asked for", async () => {
    const page = openConsole("/settings/control-store", control());
    screen.getByRole("heading", { level: 1, name: "Sign in" });
    await signIn(page, " ann ", "correct horse battery", "123 456");
    await screen.findByRole("heading", { level: 1, name: "Settings" });
    screen.getByRole("link", { name: "Control Store", current: "page" });
    expect(page.server.inputs("session.create")).toMatchObject([
      { body: { user: "ann", password: "correct horse battery", totp: "123456" } },
    ]);
  });

  test("asks for what is missing before it asks Ruralz Control", async () => {
    const { user, server } = openConsole("/", control());
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    screen.getByText("Enter your user name.");
    screen.getByText("Enter your password.");
    screen.getByText("The code has 6 digits.");
    expect(document.activeElement).toBe(screen.getByLabelText("User"));
    expect(server.calls).toEqual([]);
  });

  test("that is refused keeps the user and the password, for the next code", async () => {
    const page = openConsole("/", control());
    await signIn(page, "ann", "wrong horse battery", "123456");
    expect(textOf(await screen.findByRole("alert"))).toBe(
      "The user, the password or the code is wrong, or the code was used before. Sign-in failed. " +
        "RZ-CP-026, request r-1Ten failures within 10 minutes lock an account or an address for 10 minutes.",
    );
    const value = (label: string) => screen.getByLabelText<HTMLInputElement>(label).value;
    expect([value("User"), value("Password"), value("Code")]).toEqual([
      "ann",
      "wrong horse battery",
      "",
    ]);
  });

  test("that fails for another reason tells it alone", async () => {
    const server = control().on("session.create", () => refuse(503, "RZ-CP-004", "no leader"));
    const page = openConsole("/", server);
    await signIn(page, "ann", "correct horse battery", "123456");
    expect(textOf(await screen.findByRole("alert"))).toBe(
      "Signing in failed. No leader. RZ-CP-004, request r-1",
    );
  });
});

describe("the page to sign in tells", () => {
  test("nothing to somebody who comes new", () => {
    openConsole("/", control());
    expect(screen.queryByRole("status")).toBeNull();
  });

  test("that the user signed out", async () => {
    const { user, server } = openConsole("/", control().signIn("ann", [global("viewer")]));
    await user.click(await screen.findByRole("button", { name: "ann" }));
    await user.click(screen.getByRole("button", { name: "Sign out" }));
    expect(textOf(await screen.findByRole("status"))).toBe("You are signed out.");
    expect(server.principal).toBeUndefined();
  });

  test("that the session ended", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = control().signIn("ann", []);
    server.principal = undefined;
    openConsole("/", server);
    await vi.advanceTimersByTimeAsync(2_500);
    expect(textOf(await screen.findByRole("status"))).toBe(
      "Your session ended or was revoked. Sign in to go on where you were.",
    );
  });

  test("that there was no input", async () => {
    window.localStorage.setItem("ruralz-console-input", "0");
    const { server } = openConsole("/audit", control().signIn("ann", []));
    expect(textOf(await screen.findByRole("status"))).toBe(
      "You were signed out after 30 minutes without input. Sign in to go on where you were.",
    );
    expect(server.inputs("session.delete")).toHaveLength(1);
  });
});

test("a session that cannot be read says why and is tried again", async () => {
  const server = control().signIn("ann", [global("viewer")]);
  server.on("session.get", () => refuse(503, "RZ-CP-010", "this replica restores its state"));
  const { user } = openConsole("/", server);
  expect(textOf(await screen.findByRole("alert"))).toContain(
    "Reading your session failed. This replica restores its state. RZ-CP-010",
  );
  server.on("session.get", () => server.principal ?? refuse(401, "RZ-CP-026", "none"));
  await user.click(screen.getByRole("button", { name: "Try again" }));
  await screen.findByRole("heading", { level: 1, name: "Overview" });
});

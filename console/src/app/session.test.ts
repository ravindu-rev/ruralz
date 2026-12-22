// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, onTestFinished, test, vi } from "vitest";
import { Client } from "../api/client";
import type { Grant } from "../api/schema.gen";
import { now, setHidden, settled } from "../test/browser";
import { FakeServer, refuse } from "../test/server";
import { Activity, idleLimit } from "./activity";
import { Session, checkEvery } from "./session";

const viewer: Grant = { role: "viewer", scope: { kind: "global" } };
const credentials = { user: "ann", password: "p", totp: "123456" };

beforeEach(() => {
  vi.useFakeTimers({ now });
});

/** Returns the session of a page that opens now. */
function opened(server: FakeServer) {
  const client = new Client({ fetch: server.fetch, cookies: () => server.cookies });
  const activity = new Activity();
  const session = new Session(client, activity);
  const phases: string[] = [session.getSnapshot().phase];
  onTestFinished(session.subscribe(() => phases.push(session.getSnapshot().phase)));
  return { session, activity, client, phases };
}

describe("a page opened", () => {
  test("without cookies is signed out and asks nothing", async () => {
    const server = new FakeServer();
    const { session } = opened(server);
    await settled();
    expect(session.getSnapshot()).toEqual({ phase: "signed-out", reason: undefined });
    expect(server.calls).toEqual([]);
  });

  test("with a session reads whose it is", async () => {
    const server = new FakeServer().signIn("ann", [viewer]);
    const { session, phases } = opened(server);
    await settled();
    expect(phases).toEqual(["starting", "signed-in"]);
    expect(session.getSnapshot()).toEqual({ phase: "signed-in", principal: server.principal });
  });

  test("with the cookies of a session that ended says so after 2 seconds", async () => {
    const server = new FakeServer().signIn("ann", [viewer]);
    server.principal = undefined;
    const { session } = opened(server);
    await vi.advanceTimersByTimeAsync(1_999);
    expect(session.getSnapshot().phase).toBe("starting");
    await vi.advanceTimersByTimeAsync(251);
    expect(session.getSnapshot()).toEqual({ phase: "signed-out", reason: "ended" });
  });

  test("while Ruralz Control is away says so and goes on trying", async () => {
    const server = new FakeServer().signIn("ann", [viewer]);
    server.on("session.get", () => refuse(503, "RZ-CP-010", "starting"));
    const { session } = opened(server);
    await settled();
    expect(session.getSnapshot()).toMatchObject({ phase: "starting", error: { status: 503 } });
    server.on("session.get", () => server.principal ?? refuse(401, "RZ-CP-026", "none"));
    await vi.advanceTimersByTimeAsync(2_000);
    expect(session.getSnapshot().phase).toBe("signed-in");
  });

  test("the next day ends the session at once", async () => {
    const server = new FakeServer().signIn("ann", [viewer]);
    window.localStorage.setItem("ruralz-console-input", String(now - idleLimit));
    const { session } = opened(server);
    await settled();
    expect(session.getSnapshot()).toEqual({ phase: "signed-out", reason: "idle" });
    expect(server.calls.map(({ name }) => name)).toEqual(["session.delete"]);
  });
});

describe("signing in", () => {
  test("starts the session and its idle time", async () => {
    const server = new FakeServer();
    const { session, activity, phases } = opened(server);
    window.localStorage.setItem("ruralz-console-input", String(now - idleLimit));
    await session.signIn(credentials);
    await settled();
    expect(phases).toEqual(["signed-out", "starting", "signed-in"]);
    expect(server.inputs("session.create")).toMatchObject([{ body: credentials }]);
    expect(activity.expired()).toBe(false);
  });

  test("is tried again on a replica that does not know the session yet", async () => {
    const server = new FakeServer();
    const { session } = opened(server);
    let reads = 0;
    server.on("session.get", () => {
      reads += 1;
      return reads < 4 || server.principal === undefined
        ? refuse(401, "RZ-CP-026", "no session")
        : server.principal;
    });
    await session.signIn(credentials);
    await vi.advanceTimersByTimeAsync(750);
    expect(session.getSnapshot().phase).toBe("signed-in");
  });

  test("that is refused changes nothing and tells why", async () => {
    const server = new FakeServer();
    server.on("session.create", () => refuse(401, "RZ-CP-026", "sign-in failed"));
    const { session, phases } = opened(server);
    await expect(session.signIn(credentials)).rejects.toMatchObject({ code: "RZ-CP-026" });
    expect(phases).toEqual(["signed-out"]);
  });
});

describe("a session", () => {
  /** Returns a page that is signed in. */
  async function signedIn() {
    const server = new FakeServer().signIn("ann", [viewer]);
    const page = opened(server);
    await settled();
    return { server, ...page };
  }

  test("takes over its grants every minute", async () => {
    const { server, session, phases } = await signedIn();
    server.signIn("ann", []);
    await vi.advanceTimersByTimeAsync(checkEvery - 1);
    expect(session.getSnapshot()).toMatchObject({ principal: { grants: [viewer] } });
    await vi.advanceTimersByTimeAsync(1);
    expect(session.getSnapshot()).toMatchObject({ principal: { grants: [] } });
    await vi.advanceTimersByTimeAsync(checkEvery);
    expect(phases).toEqual(["starting", "signed-in", "signed-in"]);
  });

  test("is checked when its tab is shown again", async () => {
    const { server, session } = await signedIn();
    setHidden(true);
    server.principal = undefined;
    setHidden(false);
    await vi.advanceTimersByTimeAsync(2_250);
    expect(session.getSnapshot()).toEqual({ phase: "signed-out", reason: "ended" });
  });

  test("is checked when another operation is refused", async () => {
    const { server, session, client } = await signedIn();
    server.principal = undefined;
    await expect(client.call("replicas.health", {})).rejects.toMatchObject({ status: 401 });
    await vi.advanceTimersByTimeAsync(2_250);
    expect(session.getSnapshot()).toEqual({ phase: "signed-out", reason: "ended" });
  });

  test("outlasts a failure of Ruralz Control", async () => {
    const { server, session } = await signedIn();
    server.on("session.get", () => Promise.reject(new TypeError("failed to fetch")));
    await vi.advanceTimersByTimeAsync(10 * checkEvery);
    expect(session.getSnapshot().phase).toBe("signed-in");
  });

  test("ends with signing out", async () => {
    const { server, session } = await signedIn();
    await session.signOut();
    expect(session.getSnapshot()).toEqual({ phase: "signed-out", reason: "signed-out" });
    expect(server.calls.at(-1)?.name).toBe("session.delete");
  });

  test("that the server ended already is signed out without a failure", async () => {
    const { server, session } = await signedIn();
    server.principal = undefined;
    await session.signOut();
    expect(session.getSnapshot()).toEqual({ phase: "signed-out", reason: "signed-out" });
  });

  test("goes on when signing out fails", async () => {
    const { server, session } = await signedIn();
    server.on("session.delete", () => refuse(503, "RZ-CP-004", "no leader"));
    await expect(session.signOut()).rejects.toMatchObject({ code: "RZ-CP-004" });
    expect(session.getSnapshot().phase).toBe("signed-in");
  });

  test("ends when the user has left, whether Ruralz Control is there or not", async () => {
    const { server, session, activity } = await signedIn();
    server.on("session.delete", () => Promise.reject(new TypeError("failed to fetch")));
    activity.onIdle?.();
    await settled();
    expect(session.getSnapshot()).toEqual({ phase: "signed-out", reason: "idle" });
    expect(server.calls.at(-1)?.name).toBe("session.delete");
  });
});

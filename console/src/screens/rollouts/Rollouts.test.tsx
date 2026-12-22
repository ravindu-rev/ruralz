// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen, within } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import type { Grant, RolloutDetail } from "../../api/schema.gen";
import { liveEvery, retryAfterFailure } from "../../app/resource";
import { inMinutes } from "../../test/browser";
import { global, healthOf } from "../../test/data";
import {
  clusterOf,
  digestOf,
  environmentOf,
  fleetServer,
  inCluster,
  omit,
  rolloutOf,
} from "../../test/fleet";
import {
  dialogOf,
  factsOf,
  giveCode,
  openConsole,
  rowsOf,
  tableOf,
  textOf,
} from "../../test/render";
import { refuse } from "../../test/server";

const { id } = rolloutOf();
const operator = [inCluster("operator", "prod-eu"), global("viewer")];
const approver = [inCluster("approver", "prod-eu"), global("viewer")];
const onHold = () =>
  healthOf(["a"], { hold: { since: inMinutes(-10), reason: "restore" } as const });
const holdRefusal = "The restore hold is on: an admin confirms it in Settings first.";
const caption = "Rollouts, newest first";

describe("the Rollouts", () => {
  test("are listed with what each delivers and where it stands", async () => {
    const server = fleetServer(global("viewer")).on("rollouts.list", () => ({
      rollouts: [
        rolloutOf({ state: "failed", code: "RZ-CFG-010", reason: "RZ-CFG-010: node a refused" }),
        rolloutOf({
          id: "01J9ZK3M7Q8R2T4V6X8Y0A1B2D",
          cluster: "prod-us",
          state: "pending",
          batches: 0,
          dispatched: 0,
        }),
      ],
    }));
    openConsole("/rollouts", server);
    expect(rowsOf(await tableOf(caption))).toEqual([
      [
        id,
        "prod-eu",
        "rev-aaaaaaaaaaaaCopyCommit 0123456789ab Raise the timeout",
        "FailedNode a refused. RZ-CFG-010",
        "1 of 2 batches, 20 Nodes",
        "2026-12-22 13:40:00 20 min ago",
      ],
      [
        "01J9ZK3M7Q8R2T4V6X8Y0A1B2D",
        "prod-us",
        "rev-aaaaaaaaaaaaCopyCommit 0123456789ab Raise the timeout",
        "Pending",
        "No plan yet",
        "2026-12-22 13:40:00 20 min ago",
      ],
    ]);
    expect(screen.getByRole("link", { name: id }).getAttribute("href")).toBe(
      `/console/rollouts/${id}`,
    );
  });

  test("are filtered by Environment, Cluster and state, in the address", async () => {
    const server = fleetServer(global("viewer"))
      .on("rollouts.list", () => ({ rollouts: [] }))
      .on("environments.list", () => ({
        environments: [environmentOf("dev"), environmentOf("prod")],
      }))
      .on("clusters.list", () => ({
        clusters: [clusterOf("dev-eu", { environment: "dev" }), clusterOf("prod-eu")],
      }));
    const { user } = openConsole("/rollouts?state=nonsense", server);
    await screen.findByText("No Rollout matches.");
    await screen.findByRole("option", { name: "dev-eu" });
    await user.selectOptions(screen.getByLabelText("Environment"), "prod");
    // Only the Clusters of the Environment are left to choose from.
    expect(screen.queryByRole("option", { name: "dev-eu" })).toBeNull();
    await user.selectOptions(screen.getByLabelText("Cluster"), "prod-eu");
    await user.selectOptions(screen.getByLabelText("State"), "Rolled back");
    expect(window.location.search).toBe("?environment=prod&cluster=prod-eu&state=rolled-back");
    await vi.waitFor(() => {
      expect(server.inputs("rollouts.list").map(({ query }) => query)).toEqual([
        {},
        { environment: "prod" },
        { environment: "prod", cluster: "prod-eu" },
        { environment: "prod", cluster: "prod-eu", state: "rolled-back" },
      ]);
    });
    // Another Environment has other Clusters.
    await user.selectOptions(screen.getByLabelText("Environment"), "dev");
    expect(window.location.search).toBe("?environment=dev&state=rolled-back");
  });

  test("have no filter that has nothing to choose, unless the address names one", async () => {
    const server = fleetServer(inCluster("viewer", "prod-eu"))
      .on("rollouts.list", () => ({ rollouts: [] }))
      .on("environments.list", () => ({ environments: [] }))
      .on("clusters.list", () => ({ clusters: [clusterOf("prod-eu")] }));
    const { services } = openConsole("/rollouts", server);
    await screen.findByRole("option", { name: "prod-eu" });
    await vi.waitFor(() => {
      expect(screen.queryByLabelText("Environment")).toBeNull();
    });
    act(() => {
      services.router.navigate("/rollouts?environment=prod");
    });
    // It is there to be taken back.
    await screen.findByRole("option", { name: "Any Environment" });
    screen.getByText("There is no Environment, or your roles cover none.");
  });

  test("come page by page and are read again every ten seconds", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const older = rolloutOf({ id: "01J9ZK3M7Q8R2T4V6X8Y0A1B2A", state: "complete" });
    const server = fleetServer(global("viewer")).on("rollouts.list", ({ query }) =>
      query?.cursor === undefined ? { rollouts: [rolloutOf()], next: id } : { rollouts: [older] },
    );
    const { user } = openConsole("/rollouts", server);
    await tableOf(caption);
    screen.getByText("There are older Rollouts.");
    await user.click(screen.getByRole("button", { name: "Show more" }));
    await screen.findByRole("link", { name: older.id });
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
    server.on("rollouts.list", () => ({ rollouts: [rolloutOf({ state: "complete" })] }));
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    expect(rowsOf(screen.getByRole("table", { name: caption })).map((row) => row[3])).toEqual([
      "Complete",
    ]);
  });
});

describe("starting a Rollout", () => {
  const list = (...grants: Grant[]) =>
    fleetServer(...grants).on("rollouts.list", () => ({ rollouts: [] }));

  test("takes a Cluster and a Revision that it completed, then a code", async () => {
    const started = rolloutOf({ startedBy: "dan" });
    const server = list(...operator)
      .on("clusters.list", () => ({ clusters: [clusterOf("prod-eu"), clusterOf("prod-us")] }))
      .on("rollouts.start", () => started)
      .on("rollouts.get", () => started);
    const page = openConsole("/rollouts", server);
    const { user } = page;
    await user.click(await screen.findByRole("button", { name: "Start a Rollout" }));
    const dialog = await dialogOf("Start a Rollout");
    dialog.getByText(/^A new Revision reaches a Cluster through the promotion/);
    expect(dialog.queryByRole("table")).toBeNull();
    await dialog.findByRole("option", { name: "prod-us" });
    await user.selectOptions(dialog.getByLabelText("Cluster"), "prod-us");
    const targets = await tableOf("Revisions that Cluster prod-us completed, newest first");
    expect(rowsOf(targets)).toHaveLength(3);
    // The operator's role is bound to the other Cluster.
    dialog.getByRole("button", {
      name: "Revert to rev-bbbbbbbbbbbb",
      description: "Needs the operator role for Cluster prod-us or Environment prod.",
    });
    await user.selectOptions(dialog.getByLabelText("Cluster"), "prod-eu");
    await user.click(await dialog.findByRole("button", { name: "Revert to rev-bbbbbbbbbbbb" }));
    const confirm = await dialogOf("Revert Cluster prod-eu to rev-bbbbbbbbbbbb");
    await user.click(confirm.getByRole("button", { name: "Start the Rollout" }));
    await giveCode(page);
    await screen.findByText("Cluster prod-eu returns to rev-bbbbbbbbbbbb.");
    expect(server.inputs("rollouts.start")).toMatchObject([
      { body: { cluster: "prod-eu", digest: digestOf("b") } },
    ]);
    expect(window.location.pathname).toBe(`/console/rollouts/${id}`);
  });

  test("begins with the Cluster that the list shows, and can be left", async () => {
    const { user } = openConsole("/rollouts?cluster=prod-eu", list(...operator));
    await user.click(await screen.findByRole("button", { name: "Start a Rollout" }));
    const dialog = await dialogOf("Start a Rollout");
    await tableOf("Revisions that Cluster prod-eu completed, newest first");
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  test("needs the operator role somewhere", async () => {
    openConsole("/rollouts", list(global("viewer")));
    await screen.findByRole("button", {
      name: "Start a Rollout",
      description: "Needs the operator role.",
    });
  });

  test("waits for the end of the restore hold", async () => {
    openConsole("/rollouts", list(...operator).on("replicas.health", onHold));
    await screen.findByRole("button", { name: "Start a Rollout", description: holdRefusal });
  });
});

/** Opens the page of a Rollout for dan with some grants. */
function rollout(change: Partial<RolloutDetail>, ...grants: Grant[]) {
  const server = fleetServer(...grants).on("rollouts.get", () => rolloutOf(change));
  return openConsole(`/rollouts/${id}`, server);
}

const batches = "Batches in the order they are sent";

describe("a Rollout", () => {
  test("shows what it delivers, how, and what it waits for", async () => {
    rollout(
      {
        waitsFor: { reason: "the gate of batch 1 runs until 2026-12-22T14:05:00Z", external: [] },
        spec: { canary: { percent: 5, bake: "30m" }, autoRollback: false },
      },
      global("viewer"),
    );
    await screen.findByRole("heading", { level: 1, name: `Rollout ${id}` });
    await tableOf(batches);
    expect(factsOf()).toMatchObject({
      State: "Canary",
      "Waits for": "The gate of batch 1 runs until 2026-12-22 14:05:00.",
      Progress: "1 of 2 batches, 20 Nodes",
      Cluster: "prod-eu of Environment prod",
      Delivers: "rev-aaaaaaaaaaaaCopy",
      Replaces: "rev-bbbbbbbbbbbbCopy",
      Source: "Commit 0123456789ab Raise the timeout Copy",
      Authors: "ana Verified",
      "Started by": "promotion 01J9ZK3M7Q8R2T4V6X8Y0A1B1P",
      Strategy: "Canary: 5% of the Nodes for 30m, then the others in batches",
      "When it fails": "It pauses for an operator",
      "5xx before it":
        "12 (0.10%) of 12,000 requests, on the Nodes with the Revision that it replaces",
      Recorded: "2026-12-22 13:30:00 30 min ago",
      "First batch sent": "2026-12-22 13:31:00 29 min ago",
      Updated: "2026-12-22 13:40:00 20 min ago",
    });
    screen.getByRole("link", { name: "All Rollouts" });
    expect(screen.queryByRole("heading", { name: "Approval of the revert" })).toBeNull();
    expect(screen.queryByRole("heading", { name: "Nodes that hold it back" })).toBeNull();
  });

  test("that is a revert names who started it, and the first of a Cluster replaces nothing", async () => {
    const first = {
      ...omit(rolloutOf(), "previous", "promotion", "startedAt"),
      startedBy: "bo",
      baseline: { requests: 40, serverErrors: 0, from: "recent" } as const,
    };
    const server = fleetServer(global("viewer")).on("rollouts.get", () => first);
    openConsole(`/rollouts/${id}`, server);
    await tableOf(batches);
    expect(factsOf()).toMatchObject({
      "Started by": "bo, as a revert",
      Replaces: "Nothing, it is the Cluster's first",
      "5xx before it": "0 (0.00%) of 40 requests, in the 15 minutes before",
    });
    expect(factsOf()).not.toHaveProperty("First batch sent");
  });

  test("before its plan says so and has no batches", async () => {
    rollout(
      {
        state: "pending",
        plan: [],
        batches: 0,
        dispatched: 0,
        nodes: 0,
        baseline: { requests: 0, serverErrors: 0 },
        waitsFor: { reason: "1 of 4 enrolled Nodes are connected", external: [] },
      },
      global("viewer"),
    );
    await screen.findByText("No plan yet");
    expect(factsOf()["Waits for"]).toBe("1 of 4 enrolled Nodes are connected.");
    expect(factsOf()).not.toHaveProperty("5xx before it");
    expect(screen.queryByRole("table")).toBeNull();
  });

  test("shows its batches with what their Nodes answered and served", async () => {
    const [canary, rest] = rolloutOf().plan;
    if (canary === undefined || rest === undefined) {
      throw new Error("the Rollout has two batches");
    }
    rollout(
      {
        plan: [
          omit({ ...canary, serverErrors: 25, rejections: 3 }, "gateEndsAt"),
          { ...rest, dispatched: true, acked: 15, waiting: 2, lagging: 1 },
        ],
        gates: [
          {
            batch: 0,
            outcome: "passed",
            at: inMinutes(-10),
            requests: 1_000,
            serverErrors: 25,
            rejections: 3,
          },
        ],
      },
      global("viewer"),
    );
    expect(rowsOf(await tableOf(batches))).toEqual([
      ["1, the canary", "2", "2", "0", "0", "1,000", "25 (2.50%)", "3", "Passed"],
      ["2", "18", "15", "2", "1", "0", "0", "0", "Opens once every Node answered"],
    ]);
  });

  test("shows which Nodes keep it from going on and why", async () => {
    const nodes: RolloutDetail["outstanding"] = [
      {
        nodeId: "eu-1",
        batch: 0,
        state: "nack",
        code: "RZ-CFG-010",
        detail: "Upstream orders has no Target",
        at: inMinutes(-2),
        connected: true,
        ready: true,
        activeDigest: digestOf("b"),
      },
      {
        nodeId: "eu-2",
        batch: 1,
        late: true,
        state: "quarantined",
        quarantine: "operator",
        detail: "disk full",
        connected: true,
        ready: false,
        activeDigest: digestOf("d"),
      },
      {
        nodeId: "eu-3",
        batch: 1,
        state: "quarantined",
        quarantine: "lagging",
        connected: false,
        ready: false,
      },
      { nodeId: "eu-4", batch: 1, state: "waiting", connected: true, ready: true },
    ];
    rollout({ outstanding: nodes, outstandingCount: 1_204 }, global("viewer"));
    const table = await tableOf(
      "Nodes that refused the Revision, lag, are quarantined or did not answer",
    );
    expect(rowsOf(table)).toEqual([
      [
        "eu-1",
        "1",
        "NACK",
        "Upstream orders has no Target. RZ-CFG-010",
        "rev-bbbbbbbbbbbbCopy",
        "Connected and ready",
        "2026-12-22 13:58:00 2 min ago",
      ],
      [
        "eu-2",
        "Late",
        "Quarantined",
        "An operator quarantined it: disk full.",
        "rev-ddddddddddddCopy",
        "Connected, not ready",
        "",
      ],
      [
        "eu-3",
        "2",
        "Quarantined",
        "It answered neither the assignment nor its retries.",
        "No Revision",
        "Not connected",
        "",
      ],
      ["eu-4", "2", "Waiting", "", "No Revision", "Connected and ready", ""],
    ]);
    screen.getByText("And 1,200 more Nodes.");
    // What a Node runs besides the Rollout's own Revisions may be recorded nowhere.
    const nodesTable = within(table);
    nodesTable.getByRole("link", { name: "rev-bbbbbbbbbbbb" });
    expect(nodesTable.queryByRole("link", { name: "rev-dddddddddddd" })).toBeNull();
    expect(nodesTable.getByRole("link", { name: "eu-1" }).getAttribute("href")).toBe(
      "/console/nodes/eu-1",
    );
  });

  test("that goes back says where to, and takes no action", async () => {
    rollout(
      {
        code: "RZ-CFG-010",
        reason: "RZ-CFG-010: Node eu-1 refuses the Revision",
        revert: { at: inMinutes(-1), seq: 9 },
      },
      ...operator,
    );
    await tableOf(batches);
    expect(factsOf()["State"]).toBe(
      "Rolling backReturns to rev-bbbbbbbbbbbb.Node eu-1 refuses the Revision. RZ-CFG-010",
    );
    screen.getByText(/^While the Rollout goes back, waiting are the Nodes that have not returned/);
    for (const name of ["Pause", "Resume", "Roll back"]) {
      expect(screen.queryByRole("button", { name })).toBeNull();
    }
  });

  test("is read again every ten seconds", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = rollout({}, global("viewer"));
    await tableOf(batches);
    server.on("rollouts.get", () => rolloutOf({ state: "complete", dispatched: 2 }));
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    expect(factsOf()).toMatchObject({ State: "Complete", Progress: "2 of 2 batches, 20 Nodes" });
  });

  test("cannot be read while no replica leads", async () => {
    const { server } = rollout({}, global("viewer"));
    server.on("rollouts.get", () => refuse(503, "RZ-CP-004", "no leader"));
    await screen.findByText(/^No replica leads/);
    expect(screen.queryByRole("table", { name: batches })).toBeNull();
  });

  test("stays in view, with the time it is from, while another replica takes over", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = rollout({}, global("viewer"));
    await tableOf(batches);
    server.on("rollouts.get", () => refuse(503, "RZ-CP-004", "no leader"));
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    screen.getByText(/^No replica leads.* What follows is from 2026-12-22 14:00:\d\d\.$/);
    await tableOf(batches);
    server.on("rollouts.get", () => rolloutOf({ state: "complete", dispatched: 2 }));
    await act(() => vi.advanceTimersByTimeAsync(retryAfterFailure));
    expect(screen.queryByText(/^No replica leads/)).toBeNull();
    expect(factsOf()).toMatchObject({ State: "Complete" });
  });

  test("that was discarded is there no more", async () => {
    const { server } = rollout({}, global("viewer"));
    server.on("rollouts.get", () => refuse(404, "RZ-CP-025", "there is no such Rollout"));
    expect(textOf(await screen.findByRole("alert"))).toContain("There is no such Rollout.");
    screen.getByRole("link", { name: "All Rollouts" });
  });
});

describe("pausing a Rollout", () => {
  test("happens at once and shows the Rollout as it is then", async () => {
    const { user, server } = rollout({}, ...operator);
    server.on("rollouts.pause", () => {
      const paused = rolloutOf({ state: "paused", pausedFrom: "canary", pausedBy: "dan" });
      server.on("rollouts.get", () => paused);
      return paused;
    });
    await user.click(await screen.findByRole("button", { name: "Pause" }));
    await screen.findByText("Paused the Rollout to Cluster prod-eu.");
    await screen.findByText("Paused in canary by dan.");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(server.inputs("rollouts.pause")).toMatchObject([{ path: { id } }]);
  });

  test("says why it failed", async () => {
    const { user, server } = rollout({}, ...operator);
    server.on("rollouts.pause", () => refuse(409, "RZ-CP-008", "the Rollout ended"));
    await user.click(await screen.findByRole("button", { name: "Pause" }));
    expect(textOf(await screen.findByRole("alert"))).toBe(
      "Pausing failed. The Rollout ended. RZ-CP-008, request r-1",
    );
  });

  test("goes on during the restore hold", async () => {
    const { server } = rollout({}, ...operator);
    server.on("replicas.health", onHold);
    await screen.findByRole("button", { name: "Roll back", description: holdRefusal });
    screen.getByRole("button", { name: "Pause", description: "" });
  });
});

describe("resuming a Rollout", () => {
  const waits =
    "It goes on with the Nodes that are connected now, without those that it still waits for. A Node that returns later receives the Revision with the last batch.";
  const refused: RolloutDetail["outstanding"][number] = {
    nodeId: "eu-1",
    batch: 0,
    state: "nack",
    code: "RZ-CFG-010",
    connected: true,
    ready: true,
  };
  test.each<[string, Partial<RolloutDetail>, string]>([
    [
      "that a gate paused waives what the batches so far measured",
      { state: "paused", pausedFrom: "canary", code: "RZ-CP-018", reason: "RZ-CP-018: 5xx rose" },
      "You decide in place of the gates: it goes on in canary as if the batches sent so far had passed, their lagging Nodes left behind. The gates of the other batches still count.",
    ],
    [
      "that an operator paused goes on where it was",
      { state: "paused", pausedFrom: "progressing", pausedBy: "bo" },
      "It goes on in progressing where it was paused. A gate window that is open keeps its times.",
    ],
    [
      "that an operator paused may fail for a Node that refused the Revision",
      {
        state: "paused",
        pausedFrom: "canary",
        pausedBy: "bo",
        outstanding: [refused],
        outstandingCount: 1,
      },
      "It goes on in canary where it was paused. A gate window that is open keeps its times. A Node refused the Revision: if Ruralz Control reproduces that, the Rollout fails as soon as it goes on.",
    ],
    [
      "that lacks Nodes goes on without them",
      { state: "paused", pausedFrom: "canary", short: true, reason: "2 of 4 Nodes are connected" },
      waits,
    ],
    ["that never began takes the Nodes there are", { state: "pending" }, waits],
  ])("%s", async (_, change, text) => {
    const { user, server } = rollout(change, ...operator);
    server.on("rollouts.resume", () => rolloutOf());
    await user.click(await screen.findByRole("button", { name: "Resume" }));
    const dialog = await dialogOf("Resume the Rollout to Cluster prod-eu");
    dialog.getByText(text);
    await user.click(dialog.getByRole("button", { name: "Resume" }));
    await screen.findByText("Resumed the Rollout to Cluster prod-eu.");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(server.inputs("rollouts.resume")).toMatchObject([{ path: { id } }]);
  });

  test("tells who paused it, once", async () => {
    const { user } = rollout(
      { state: "paused", pausedFrom: "canary", pausedBy: "bo", reason: "paused by bo" },
      ...operator,
    );
    await user.click(await screen.findByRole("button", { name: "Resume" }));
    const dialog = await dialogOf("Resume the Rollout to Cluster prod-eu");
    dialog.getByText("bo");
    expect(dialog.queryByText("Paused for")).toBeNull();
  });

  test("tells why a gate paused it, and may be refused in the dialog", async () => {
    const { user, server } = rollout(
      { state: "paused", pausedFrom: "canary", reason: "RZ-CP-018: 5xx rose" },
      ...operator,
    );
    server.on("rollouts.resume", () => refuse(409, "RZ-CP-023", "holds a revoked key hash"));
    await user.click(await screen.findByRole("button", { name: "Resume" }));
    const dialog = await dialogOf("Resume the Rollout to Cluster prod-eu");
    expect(dialog.queryByText("Paused by")).toBeNull();
    dialog.getByText("RZ-CP-018: 5xx rose.");
    await user.click(dialog.getByRole("button", { name: "Resume" }));
    expect(textOf(await dialog.findByRole("alert"))).toContain("Holds a revoked key hash.");
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  test("is not offered during the restore hold", async () => {
    const { server } = rollout({ state: "paused" }, ...operator);
    server.on("replicas.health", onHold);
    await screen.findByRole("button", { name: "Resume", description: holdRefusal });
  });
});

describe("rolling back a Rollout", () => {
  test("takes the Cluster's name and returns every Node", async () => {
    const { user, server } = rollout({}, ...operator);
    server.on("rollouts.rollback", () => {
      const back = rolloutOf({ revert: { at: inMinutes(0), by: "dan" } });
      server.on("rollouts.get", () => back);
      return back;
    });
    await user.click(await screen.findByRole("button", { name: "Roll back" }));
    const dialog = await dialogOf("Roll back Cluster prod-eu to rev-bbbbbbbbbbbb");
    dialog.getByText(digestOf("a"));
    dialog.getByText(digestOf("b"));
    dialog.getByText(
      "Every Node of the Cluster receives the Revision before again, all at once, and the Rollout ends. The promotion that it belongs to stops, so the Clusters after this one keep what they run.",
    );
    const go = dialog.getByRole("button", { name: "Roll back" });
    await user.click(go);
    dialog.getByText("Type prod-eu exactly.");
    expect(server.inputs("rollouts.rollback")).toEqual([]);
    await user.type(dialog.getByLabelText("Type prod-eu to confirm"), "prod-eu");
    await user.click(go);
    await screen.findByText("Rolling back Cluster prod-eu.");
    await screen.findByText("Returns to rev-bbbbbbbbbbbb, for dan.");
    expect(server.inputs("rollouts.rollback")).toMatchObject([{ path: { id } }]);
  });

  test("of a Cluster's first says that there is nothing to return to", async () => {
    const first = omit(rolloutOf(), "previous", "promotion");
    const server = fleetServer(...operator).on("rollouts.get", () => first);
    const { user } = openConsole(`/rollouts/${id}`, server);
    await user.click(await screen.findByRole("button", { name: "Roll back" }));
    const dialog = await dialogOf("Roll back the first Rollout to Cluster prod-eu");
    dialog.getByText(
      "The Cluster ran no Revision before, so there is none to return to: the Rollout ends as rolled back only if no Node activated its Revision, and as failed otherwise.",
    );
    expect(dialog.queryByText("Returns to")).toBeNull();
  });

  test("is not offered to a Revision that holds a revoked API key hash", async () => {
    rollout(
      {
        state: "paused",
        code: "RZ-CP-023",
        reason: "RZ-CP-023: the Revision before holds a revoked API key hash",
      },
      ...operator,
    );
    await screen.findByRole("button", {
      name: "Roll back",
      description:
        "The Revision before holds a revoked API key hash, which is never delivered again.",
    });
    screen.getByRole("button", { name: "Resume", description: "" });
  });

  test("needs the operator role where the Rollout is", async () => {
    rollout({}, global("viewer"));
    await screen.findByRole("button", {
      name: "Roll back",
      description: "Needs the operator role for Cluster prod-eu or Environment prod.",
    });
  });
});

describe("a revert that is held", () => {
  const held: Partial<RolloutDetail> = {
    state: "pending",
    startedBy: "cy",
    plan: [],
    batches: 0,
    dispatched: 0,
    held: { reasons: ["older-target", "security-impact"], needs: 2, approvals: [] },
    impact: { impacts: ["security", "traffic"], grantsCapability: false, unknown: false },
    waitsFor: { code: "RZ-CP-006", reason: "the revert waits for 2 of 2 approvals", external: [] },
  };
  const what = "the revert of Cluster prod-eu to rev-aaaaaaaaaaaa";
  const byBo = { user: "bo", at: inMinutes(-5) };

  test("shows why, what it changes and who approved it", async () => {
    rollout(
      {
        ...held,
        held: { reasons: ["older-target", "security-impact"], needs: 2, approvals: [byBo] },
      },
      global("viewer"),
    );
    await screen.findByRole("heading", { name: "Approval of the revert" });
    expect(factsOf()).toMatchObject({
      State:
        "Held for approval1 of 2 approvals, by bo, needed for an older target than the Revision replaced last and security impact.",
      "Needed for": "an older target than the Revision replaced lastsecurity impact",
      Approvals: "1 of 2 approvalsbo, 2026-12-22 13:55:00 5 min ago",
      Impact: "security traffic",
      "What changes": "Compare it with rev-bbbbbbbbbbbb",
    });
    // The state says what it waits for.
    expect(factsOf()).not.toHaveProperty("Waits for");
  });

  test("changes everything in a Cluster that ran nothing before", async () => {
    const server = fleetServer(global("viewer")).on("rollouts.get", () =>
      omit(rolloutOf(held), "previous"),
    );
    openConsole(`/rollouts/${id}`, server);
    await screen.findByRole("heading", { name: "Approval of the revert" });
    expect(factsOf()).toMatchObject({
      "What changes": "Everything, as the Cluster ran nothing before",
    });
  });

  test("goes on once enough approvers gave a code", async () => {
    const page = rollout(held, ...approver);
    const { user, server } = page;
    server.on("rollouts.approve", () => {
      const once = rolloutOf({
        ...held,
        held: {
          reasons: ["older-target"],
          needs: 2,
          approvals: [{ user: "dan", at: inMinutes(0) }],
        },
      });
      server.on("rollouts.get", () => once);
      return once;
    });
    await user.click(await screen.findByRole("button", { name: "Approve" }));
    const dialog = await dialogOf(`Approve ${what}`);
    dialog.getByText(digestOf("a"));
    dialog.getByText("cy");
    dialog.getByText(/, once 1 more approver approved it\.$/);
    await user.click(dialog.getByRole("button", { name: "Approve" }));
    await giveCode(page);
    await screen.findByText(`Approved ${what}: 1 of 2 approvals, by dan.`);
    expect(server.inputs("rollouts.approve")).toMatchObject([
      { path: { id }, body: { digest: digestOf("a") } },
    ]);
    // Their approval counts once.
    await screen.findByRole("button", {
      name: "Approve",
      description: "You approved it already: it waits for someone else.",
    });
  });

  test("goes on with the last approval that it needs", async () => {
    const page = rollout({ ...held, held: { reasons: ["older-target"], needs: 1 } }, ...approver);
    const { user, server } = page;
    server.on("rollouts.approve", () => rolloutOf({ state: "pending", startedBy: "cy" }));
    await user.click(await screen.findByRole("button", { name: "Approve" }));
    const dialog = await dialogOf(`Approve ${what}`);
    dialog.getByText("The Rollout delivers the Revision to the Nodes of the Cluster.");
    await user.click(dialog.getByRole("button", { name: "Approve" }));
    await giveCode(page);
    await screen.findByText(`Approved ${what}.`);
  });

  test("is not approved by whoever started it", async () => {
    rollout({ ...held, startedBy: "dan" }, ...approver);
    await screen.findByRole("button", {
      name: "Approve",
      description: "You asked for this, so someone else approves it.",
    });
  });

  test("is discarded when it is turned down, with a reason", async () => {
    const { user, server } = rollout(held, ...operator);
    server.on("rollouts.reject", () => undefined).on("rollouts.list", () => ({ rollouts: [] }));
    await user.click(await screen.findByRole("button", { name: "Reject" }));
    const dialog = await dialogOf(`Reject ${what}`);
    dialog.getByText("The Cluster keeps what it runs, and the Rollout is discarded.");
    await user.type(dialog.getByLabelText("Reason, optional"), " Not tonight ");
    await user.click(dialog.getByRole("button", { name: "Reject" }));
    await screen.findByText(`Rejected ${what}.`);
    expect(server.inputs("rollouts.reject")).toMatchObject([
      { path: { id }, body: { digest: digestOf("a"), reason: "Not tonight" } },
    ]);
    // Its page is gone, so the list of the Cluster's follows.
    expect(window.location.pathname + window.location.search).toBe(
      "/console/rollouts?cluster=prod-eu",
    );
  });

  test("is turned down without a reason too", async () => {
    const { user, server } = rollout(held, ...operator);
    server.on("rollouts.reject", () => undefined).on("rollouts.list", () => ({ rollouts: [] }));
    await user.click(await screen.findByRole("button", { name: "Reject" }));
    const dialog = await dialogOf(`Reject ${what}`);
    await user.click(dialog.getByRole("button", { name: "Reject" }));
    await screen.findByText(`Rejected ${what}.`);
    expect(server.inputs("rollouts.reject")[0]?.body).toEqual({ digest: digestOf("a") });
  });
});

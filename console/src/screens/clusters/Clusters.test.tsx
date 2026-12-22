// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import type { ClusterDetail, Grant } from "../../api/schema.gen";
import { liveEvery } from "../../app/resource";
import { inMinutes } from "../../test/browser";
import { global, healthOf } from "../../test/data";
import {
  clusterOf,
  digestOf,
  environmentOf,
  fleetServer,
  inCluster,
  inEnvironment,
  omit,
  programmed,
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

describe("the Clusters", () => {
  const eu = clusterOf("prod-eu", {
    connected: 18,
    nodeCount: 20,
    rollout: rolloutOf(),
    conditions: [
      ...programmed.slice(0, 2),
      { type: "Programmed", status: "False", reason: "RolloutPending" },
    ],
  });
  const us = {
    ...omit(
      clusterOf("prod-us", { strategy: "all-at-once", connected: 0 }),
      "promoted",
      "nodeCount",
    ),
  };

  test("are listed with what each runs", async () => {
    const server = fleetServer(global("viewer")).on("clusters.list", () => ({
      clusters: [eu, us],
    }));
    openConsole("/clusters", server);
    expect(rowsOf(await tableOf("Clusters"))).toEqual([
      [
        "prod-eu",
        "prod",
        "rev-aaaaaaaaaaaaCopy",
        "18 of 20 connected",
        "Canary",
        "Not programmed yet",
        "Canary",
      ],
      [
        "prod-us",
        "prod",
        "Nothing yet",
        "0 connected, count not published yet",
        "All at once",
        "Programmed",
        "None under way",
      ],
    ]);
    const rollout = screen.getByRole("link", { name: "Canary" });
    expect(rollout.getAttribute("href")).toBe(`/console/rollouts/${rolloutOf().id}`);
  });

  test("are filtered by Environment and come page by page", async () => {
    const server = fleetServer(global("viewer")).on("clusters.list", ({ query }) => {
      if (query?.environment === "dev") {
        return { clusters: [] };
      }
      return query?.cursor === undefined ? { clusters: [eu], next: "prod-eu" } : { clusters: [us] };
    });
    const { user } = openConsole("/clusters?environment=prod", server);
    await tableOf("Clusters");
    await user.click(screen.getByRole("button", { name: "Show more" }));
    await screen.findByRole("link", { name: "prod-us" });
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
    expect(server.inputs("clusters.list").map(({ query }) => query)).toEqual([
      { environment: "prod" },
      { environment: "prod", cursor: "prod-eu" },
    ]);
  });

  test("are those of the Environment that is chosen, which the address keeps", async () => {
    const server = fleetServer(global("viewer"))
      .on("clusters.list", ({ query }) => ({
        clusters: query?.environment === "staging" ? [] : [eu, us],
      }))
      .on("environments.list", () => ({
        environments: [environmentOf("prod"), environmentOf("staging")],
      }));
    const { user } = openConsole("/clusters", server);
    await screen.findByRole("link", { name: "prod-eu" });
    await screen.findByRole("option", { name: "staging" });
    await user.selectOptions(screen.getByLabelText("Environment"), "staging");
    await screen.findByText("Environment staging has no Cluster that your roles cover.");
    expect(window.location.search).toBe("?environment=staging");
    await user.selectOptions(screen.getByLabelText("Environment"), "Any Environment");
    await screen.findByRole("link", { name: "prod-eu" });
    expect(window.location.search).toBe("");
  });

  test("say when there is none, in an Environment too", async () => {
    const server = fleetServer(global("viewer"))
      .on("clusters.list", () => ({ clusters: [] }))
      .on("environments.list", () => ({ environments: [] }));
    const { user } = openConsole("/clusters", server);
    await screen.findByText("No Cluster is defined, or your roles cover none.");
    // Nothing is left to filter them by.
    expect(screen.queryByRole("combobox")).toBeNull();
    await user.click(screen.getByRole("link", { name: "Overview" }));
    window.history.replaceState(null, "", "/console/clusters?environment=dev");
    act(() => {
      window.dispatchEvent(new PopStateEvent("popstate"));
    });
    await screen.findByText("Environment dev has no Cluster that your roles cover.");
    // The chosen one is there to see even when the list of Environments lacks it.
    expect(screen.getByLabelText<HTMLSelectElement>("Environment").value).toBe("dev");
  });

  test("cannot be read while no replica leads", async () => {
    const server = fleetServer(global("viewer")).on("clusters.list", () =>
      refuse(503, "RZ-CP-004", "no leader"),
    );
    openConsole("/clusters", server);
    await screen.findByText(/^No replica leads/);
  });
});

/** Opens Cluster prod-eu for dan with some grants. */
function cluster(change: Partial<ClusterDetail>, ...grants: Grant[]) {
  const server = fleetServer(...grants)
    .on("clusters.get", () => clusterOf("prod-eu", change))
    .on("rollouts.list", () => ({ rollouts: [rolloutOf({ state: "complete", dispatched: 2 })] }));
  return openConsole("/clusters/prod-eu", server);
}

describe("a Cluster", () => {
  test("shows how it receives Revisions and what its Nodes run", async () => {
    cluster(
      {
        spec: {
          environment: "prod",
          region: "eu-west-1",
          rollout: {
            canary: { percent: 5, bake: "30m" },
            autoRollback: false,
            gates: [
              {
                name: "errors",
                prometheus: { query: "rate(e[5m])" },
                threshold: { max: 0.5 },
                interval: "30s",
              },
              {
                name: "apdex",
                prometheus: { query: "apdex" },
                threshold: { min: 0.9 },
                interval: "1m",
              },
            ],
          },
        },
        base: digestOf("b"),
        connected: 3,
        nodeCount: 4,
        running: [{ digest: digestOf("a"), nodes: 2 }, { nodes: 1 }],
      },
      global("viewer"),
    );
    await screen.findByRole("heading", { level: 1, name: "Cluster prod-eu" });
    await tableOf("Rollouts to prod-eu, newest first");
    expect(factsOf()).toMatchObject({
      Environment: "prod",
      Region: "eu-west-1",
      "Completed last": "rev-aaaaaaaaaaaaCopy",
      Assigned: "rev-aaaaaaaaaaaaCopy",
      "Nodes that wait keep": "rev-bbbbbbbbbbbbCopy",
      Nodes: "3 of 4 connected List them",
      "They run": "rev-aaaaaaaaaaaaCopy on 2 NodesNo Revision on 1 Node",
      Strategy: "Canary: 5% of the Nodes for 30m, then the others in batches",
      "When it fails": "It pauses for an operator",
      "External gates":
        "errors: rate(e[5m]) at most 0.5, every 30sapdex: apdex at least 0.9, every 1m",
      "Defined by": "Commit 0123456789ab Raise the timeout",
    });
    screen.getByText("References resolved");
    screen.getByRole("link", { name: "All Clusters" });
  });

  test("shows the defaults of a strategy that says no more", async () => {
    cluster({}, global("viewer"));
    await tableOf("Rollouts to prod-eu, newest first");
    expect(factsOf()).toMatchObject({
      Strategy: "Canary: 10% of the Nodes for 15m, then the others in batches",
      "When it fails": "It rolls back by itself",
    });
    expect(factsOf()).not.toHaveProperty("External gates");
    expect(factsOf()).not.toHaveProperty("Nodes that wait keep");
    expect(factsOf()).not.toHaveProperty("Revoked credentials");
  });

  test("shows that a Revision reaches all of its Nodes at once", async () => {
    cluster(
      {
        strategy: "all-at-once",
        spec: { environment: "prod", rollout: { strategy: "all-at-once" } },
      },
      global("viewer"),
    );
    await tableOf("Rollouts to prod-eu, newest first");
    expect(factsOf()).toMatchObject({ Strategy: "All at once" });
  });

  test("leads those who may read it to its revocation list", async () => {
    cluster({}, inEnvironment("security-admin", "prod"));
    const link = await screen.findByRole("link", { name: "Revocation list" });
    expect(link.getAttribute("href")).toBe("/console/revocations?cluster=prod-eu");
  });

  test("shows its history and the Rollout under way", async () => {
    const { server } = cluster(
      { rollout: rolloutOf({ state: "paused", pausedFrom: "canary", pausedBy: "bo" }) },
      global("viewer"),
    );
    const [row] = rowsOf(await tableOf("The Rollout under way"));
    expect(row?.slice(0, 4)).toEqual([
      rolloutOf().id,
      "rev-aaaaaaaaaaaaCopyCommit 0123456789ab Raise the timeout",
      "PausedPaused in canary by bo.",
      "1 of 2 batches, 20 Nodes",
    ]);
    const [past] = rowsOf(await tableOf("Rollouts to prod-eu, newest first"));
    expect(past?.slice(2, 4)).toEqual(["Complete", "2 of 2 batches, 20 Nodes"]);
    expect(server.inputs("rollouts.list")).toMatchObject([{ query: { cluster: "prod-eu" } }]);
  });

  test("is read again every ten seconds, with its history", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = cluster({}, global("viewer"));
    await tableOf("Rollouts to prod-eu, newest first");
    expect(screen.queryByRole("table", { name: "The Rollout under way" })).toBeNull();
    server.on("clusters.get", () => clusterOf("prod-eu", { rollout: rolloutOf() }));
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    screen.getByRole("table", { name: "The Rollout under way" });
    expect(server.inputs("rollouts.list")).toHaveLength(2);
  });
});

describe("reverting a Cluster", () => {
  const targets = "Revisions that Cluster prod-eu completed, newest first";
  const operator = [inCluster("operator", "prod-eu"), global("viewer")];

  test("offers what it completed, but for what it serves and what is tombstoned", async () => {
    const [served, before, old] = clusterOf("prod-eu").targets;
    if (served === undefined || before === undefined || old === undefined) {
      throw new Error("the Cluster has three targets");
    }
    cluster({ targets: [served, before, { ...old, tombstoned: true }] }, ...operator);
    const rows = rowsOf(await tableOf(targets));
    expect(rows.map(([revision, source]) => [revision, source])).toEqual([
      ["rev-aaaaaaaaaaaaCopy Served", "Commit 0123456789ab Raise the timeout"],
      ["rev-bbbbbbbbbbbbCopy", "Commit 0123456789ab Raise the timeout"],
      ["rev-ccccccccccccCopy Tombstoned", "Commit 0123456789ab Raise the timeout"],
    ]);
    screen.getByRole("button", {
      name: "Revert to rev-aaaaaaaaaaaa",
      description: "The Cluster serves it already.",
    });
    screen.getByRole("button", { name: "Revert to rev-bbbbbbbbbbbb", description: "" });
    screen.getByRole("button", {
      name: "Revert to rev-cccccccccccc",
      description: "It holds a revoked API key hash, which is never delivered again.",
    });
  });

  test("starts a Rollout with a code and leads to it", async () => {
    const page = cluster({}, ...operator);
    const { user, server } = page;
    const started = rolloutOf({ id: "01J9ZK3M7Q8R2T4V6X8Y0A1NEW", startedBy: "dan" });
    server.on("rollouts.start", () => started).on("rollouts.get", () => started);
    await user.click(await screen.findByRole("button", { name: "Revert to rev-bbbbbbbbbbbb" }));
    const dialog = await dialogOf("Revert Cluster prod-eu to rev-bbbbbbbbbbbb");
    dialog.getByText(digestOf("b"));
    dialog.getByText(
      "It waits for another approver when the change has security impact, grants a Capability or cannot be told.",
    );
    const compare = dialog.getByRole("link", { name: "Compare it with rev-aaaaaaaaaaaa" });
    expect(compare.getAttribute("href")).toContain(`to=${encodeURIComponent(digestOf("b"))}`);
    await user.click(dialog.getByRole("button", { name: "Start the Rollout" }));
    await giveCode(page);
    await screen.findByText("Cluster prod-eu returns to rev-bbbbbbbbbbbb.");
    expect(server.inputs("rollouts.start")).toMatchObject([
      { body: { cluster: "prod-eu", digest: digestOf("b") } },
    ]);
    expect(window.location.pathname).toBe(`/console/rollouts/${started.id}`);
  });

  test("to an older one is recorded and waits for another approver", async () => {
    const page = cluster({}, ...operator);
    const { user, server } = page;
    const held = rolloutOf({ id: "01J9ZK3M7Q8R2T4V6X8Y0A1HED", state: "pending" });
    server
      .on("rollouts.start", () =>
        refuse(409, "RZ-CP-006", "waits for another approver", { rollout: held.id }),
      )
      .on("rollouts.get", () => held);
    await user.click(await screen.findByRole("button", { name: "Revert to rev-cccccccccccc" }));
    const dialog = await dialogOf("Revert Cluster prod-eu to rev-cccccccccccc");
    dialog.getByText(
      "It waits for another approver, as the Revision is older than the one replaced last.",
    );
    await user.click(dialog.getByRole("button", { name: "Start the Rollout" }));
    await giveCode(page);
    await screen.findByText(
      "The return of Cluster prod-eu to rev-cccccccccccc waits for another approver.",
    );
    expect(window.location.pathname).toBe(`/console/rollouts/${held.id}`);
  });

  test("that Ruralz Control refuses says why in the dialog", async () => {
    const page = cluster({}, ...operator);
    page.server.on("rollouts.start", () =>
      refuse(409, "RZ-CP-017", "not among the last 10 complete"),
    );
    await page.user.click(
      await screen.findByRole("button", { name: "Revert to rev-bbbbbbbbbbbb" }),
    );
    const dialog = await dialogOf("Revert Cluster prod-eu to rev-bbbbbbbbbbbb");
    await page.user.click(dialog.getByRole("button", { name: "Start the Rollout" }));
    await giveCode(page);
    expect(textOf(await dialog.findByRole("alert"))).toContain("Not among the last 10 complete.");
    await page.user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  const refusals: [string, Partial<ClusterDetail>, Grant[], string][] = [
    [
      "by a user without the role",
      {},
      [global("viewer")],
      "Needs the operator role for Cluster prod-eu or Environment prod.",
    ],
    [
      "while a Rollout is under way",
      { rollout: rolloutOf() },
      operator,
      `Rollout ${rolloutOf().id} is under way: one at a time.`,
    ],
  ];
  test.each(refusals)("is not offered %s", async (_, change, grants, description) => {
    cluster(change, ...grants);
    await screen.findByRole("button", { name: "Revert to rev-bbbbbbbbbbbb", description });
  });

  test("is not offered during the restore hold", async () => {
    const { server } = cluster({}, ...operator);
    const hold = { since: inMinutes(-10), reason: "restore" } as const;
    server.on("replicas.health", () => healthOf(["a"], { hold }));
    await screen.findByRole("button", {
      name: "Revert to rev-bbbbbbbbbbbb",
      description: "The restore hold is on: an admin confirms it in Settings first.",
    });
  });

  test("without anything completed before has nothing to offer", async () => {
    cluster({ targets: [] }, ...operator);
    await screen.findByText(
      "No Rollout is complete in this Cluster yet, so there is nothing to return to.",
    );
  });

  test("by a user who sees only the Cluster asks nothing about the hold", async () => {
    const { server } = cluster({}, inCluster("operator", "prod-eu"));
    await screen.findByRole("button", { name: "Revert to rev-bbbbbbbbbbbb", description: "" });
    expect(server.inputs("replicas.health")).toEqual([]);
  });
});

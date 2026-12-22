// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen, within } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import type {
  Cluster,
  Condition,
  Drift,
  DriftPage,
  Environment,
  Grant,
} from "../../api/schema.gen";
import { liveEvery } from "../../app/resource";
import { inMinutes } from "../../test/browser";
import { global, healthOf } from "../../test/data";
import {
  clusterOf,
  digestOf,
  environmentOf,
  inCluster,
  inEnvironment,
  omit,
  programmed,
  promotionOf,
  rolloutOf,
  withFleet,
} from "../../test/fleet";
import { renderWith, rowsOf, textOf } from "../../test/render";
import { FakeServer, refuse } from "../../test/server";
import { kindsOf } from "./DriftInBrief";
import { needsLook, underWay } from "./Fleet";
import { Overview } from "./Overview";

interface Fleet {
  readonly environments?: readonly Environment[];
  readonly clusters?: readonly Cluster[];
  readonly drift?: DriftPage;
}

/** Renders Overview for a user with some grants, over a fleet that is well but for what is given. */
function overview(grants: readonly Grant[], { environments, clusters, drift }: Fleet = {}) {
  const server = withFleet(new FakeServer().signIn("ann", grants));
  if (environments !== undefined) {
    server.on("environments.list", () => ({ environments }));
  }
  if (clusters !== undefined) {
    server.on("clusters.list", () => ({ clusters }));
  }
  if (drift !== undefined) {
    server.on("drift.list", () => drift);
  }
  return renderWith(<Overview />, server);
}

/** Returns the queries within a part of Overview. */
async function part(title: string) {
  const section = (await screen.findByRole("heading", { name: title })).closest("section");
  return within(section ?? document.body);
}

/** Returns the conditions of a change that is not programmed, for a reason. */
function notProgrammed(reason: string): readonly Condition[] {
  return [...programmed.slice(0, 2), { type: "Programmed", status: "False", reason }];
}

const titles = () => screen.getAllByRole("heading", { level: 2 }).map(textOf);

test("a viewer sees every part, each with the way to its screen", async () => {
  overview([global("viewer")]);
  await screen.findByText("No Rollout is under way.");
  expect(titles()).toEqual([
    "Environments",
    "Clusters",
    "Rollouts under way",
    "Drift",
    "Ruralz Control",
  ]);
  for (const [name, path] of [
    ["The whole promotion chain", "/console/environments/chain"],
    ["All Clusters", "/console/clusters"],
    ["All Rollouts", "/console/rollouts"],
    ["All Drift", "/console/drift"],
    ["Replicas in Settings", "/console/settings/replicas"],
  ] as const) {
    expect(screen.getByRole("link", { name }).getAttribute("href")).toBe(path);
  }
});

describe("the Environments", () => {
  test("show what they serve and what waits before them, in the order of the chain", async () => {
    const from = (name: string) => ({ promotion: { from: name } });
    const promotion = promotionOf();
    overview([global("viewer")], {
      environments: [
        environmentOf("prod", {
          spec: from("staging"),
          mixed: true,
          clusters: [{ name: "prod-eu", promoted: digestOf("a") }, { name: "prod-us" }],
          conditions: notProgrammed("RolloutPending"),
          promotions: [
            promotion,
            { ...promotion, id: "01J9ZK3M7Q8R2T4V6X8Y0A1B0P", state: "stopped" },
          ],
        }),
        environmentOf("staging", { spec: from("dev"), clusters: [{ name: "staging-eu" }] }),
        environmentOf("dev"),
        environmentOf("lab", { clusters: [] }),
      ],
    });
    const shown = await part("Environments");
    const table = await shown.findByRole("table", { name: "What each Environment serves" });
    expect(rowsOf(table)).toEqual([
      ["dev", "rev-aaaaaaaaaaaaCopy", "Programmed", "None open"],
      ["staging", "Nothing yet", "Programmed", "None open"],
      ["prod", "Mixed", "Not programmed yet", "Awaits approvalStopped"],
      ["lab", "It has no Cluster", "Programmed", "None open"],
    ]);
    expect(
      within(table)
        .getAllByRole("link", { name: /Awaits|Stopped/ })
        .map((link) => link.getAttribute("href")),
    ).toEqual([
      "/console/environments/promotions/01J9ZK3M7Q8R2T4V6X8Y0A1B1P",
      "/console/environments/promotions/01J9ZK3M7Q8R2T4V6X8Y0A1B0P",
    ]);
  });

  test("are ten at once", async () => {
    const environments = Array.from({ length: 12 }, (_, index) => environmentOf(`e${index + 10}`));
    const { user } = overview([global("viewer")], { environments });
    const shown = await part("Environments");
    await shown.findByText(/^Showing 10 of 12\./);
    await user.click(shown.getByRole("button", { name: "Show more" }));
    expect(shown.getAllByRole("rowheader")).toHaveLength(12);
  });

  test("that a user cannot see are none", async () => {
    overview([inCluster("viewer", "prod-eu")], { environments: [] });
    await screen.findByText("No Environment is defined, or your roles cover none.");
  });
});

describe("the Clusters", () => {
  test("that are well are a number", async () => {
    overview([global("viewer")], {
      clusters: [
        clusterOf("prod-eu"),
        clusterOf("prod-us", { connected: 1_000, nodeCount: 1_000 }),
      ],
    });
    const shown = await part("Clusters");
    await shown.findByText(
      "2 Clusters with 1,002 connected Nodes. No change was refused or stopped, and no Cluster lost all of its Nodes.",
    );
    expect(shown.queryByRole("table")).toBeNull();
  });

  test("that need a look are listed with why", async () => {
    overview([global("viewer")], {
      clusters: [
        clusterOf("prod-eu"),
        clusterOf("prod-us", { conditions: notProgrammed("RolloutFailed") }),
        clusterOf("prod-ap", { connected: 0, nodeCount: 6 }),
      ],
    });
    const shown = await part("Clusters");
    await shown.findByText("3 Clusters with 4 connected Nodes. 2 to look at:");
    expect(rowsOf(shown.getByRole("table", { name: "Clusters to look at" }))).toEqual([
      ["prod-us", "prod", "Rollout failed", "2 of 2 connected"],
      ["prod-ap", "prod", "Programmed", "No Node connected"],
    ]);
  });

  test("that a user cannot see are none", async () => {
    overview([inEnvironment("viewer", "dev")], { clusters: [] });
    await screen.findByText("No Cluster is defined, or your roles cover none.");
  });

  test.each<[string, Partial<Cluster>, boolean]>([
    ["runs its newest change", {}, false],
    ["is on its way to it", { conditions: notProgrammed("RolloutPending") }, false],
    ["has a paused Rollout", { conditions: notProgrammed("RolloutPaused") }, true],
    ["went back", { conditions: notProgrammed("RolledBack") }, true],
    [
      "has a change that is not valid",
      {
        conditions: [
          { type: "Accepted", status: "False", reason: "Invalid" },
          { type: "ResolvedRefs", status: "Unknown", reason: "NotChecked" },
        ],
      },
      true,
    ],
    ["lost all of its Nodes", { connected: 0 }, true],
  ])("a Cluster that %s: %o", (_, change, want) => {
    expect(needsLook(clusterOf("prod-eu", change))).toBe(want);
  });

  test("a Cluster that never had a Node needs no look", () => {
    expect(needsLook(omit(clusterOf("prod-eu", { connected: 0 }), "promoted"))).toBe(false);
  });
});

describe("the Rollouts under way", () => {
  const cluster = (name: string, id: string, change = {}) =>
    clusterOf(name, { rollout: rolloutOf({ id, cluster: name, ...change }) });

  test("are those of every Cluster, with what they deliver and where they stand", async () => {
    overview([global("viewer")], { clusters: [cluster("prod-eu", "r1"), clusterOf("prod-us")] });
    const shown = await part("Rollouts under way");
    expect(rowsOf(await shown.findByRole("table", { name: "Rollouts under way" }))).toEqual([
      [
        "r1",
        "prod-eu",
        "rev-aaaaaaaaaaaaCopyCommit 0123456789ab Raise the timeout",
        "Canary",
        "1 of 2 batches, 20 Nodes",
        expect.stringMatching(/ 20 min ago$/),
      ],
    ]);
  });

  test("begin with those that wait for a person or go back, then the newest", () => {
    const clusters = [
      cluster("a", "r1"),
      cluster("b", "r2", { state: "paused", pausedBy: "ann" }),
      clusterOf("c"),
      cluster("d", "r4"),
      cluster("e", "r3", { revert: { at: inMinutes(-1) } }),
    ];
    expect(underWay(clusters).map(({ id }) => id)).toEqual(["r3", "r2", "r4", "r1"]);
  });
});

describe("the Drift", () => {
  const laggard: Drift = {
    kind: "laggard",
    severity: "warning",
    cluster: "prod-eu",
    environment: "prod",
    nodeId: "n1",
    since: inMinutes(-20),
    detail: "lags",
  };
  const tampering: Drift = { ...laggard, kind: "tampering", severity: "critical", nodeId: "n9" };
  const failed: Drift = {
    kind: "failed-build",
    severity: "warning",
    environment: "dev",
    detail: "x",
  };
  const replica: Drift = {
    kind: "process-configuration",
    severity: "warning",
    serverId: "control-b",
    detail: "x",
  };

  test("is counted by kind, with where it is and since when", async () => {
    const elsewhere = ["prod-us", "prod-ap", "prod-sa"].map((name, index) => ({
      ...laggard,
      cluster: name,
      since: inMinutes(-30 - index),
    }));
    overview([global("viewer")], {
      drift: {
        drift: [tampering, laggard, { ...laggard, nodeId: "n2" }, ...elsewhere, failed, replica],
      },
    });
    const shown = await part("Drift");
    const table = await shown.findByRole("table", { name: "Drift by kind, critical first" });
    expect(rowsOf(table)).toEqual([
      ["Critical Local tampering", "1", "Cluster prod-eu", expect.stringMatching(/ 20 min ago$/)],
      [
        "Warning Laggard",
        "5",
        "Cluster prod-euCluster prod-usCluster prod-apand 1 more",
        expect.stringMatching(/ 32 min ago$/),
      ],
      ["Warning Failed build", "1", "Environment dev", ""],
      ["Warning Another process configuration", "1", "Replica control-b", ""],
    ]);
  });

  test("that is none says so", async () => {
    overview([global("viewer")]);
    await screen.findByText("Nothing differs from what its sources say.");
  });

  test("of more entries than an answer holds says so", async () => {
    const { server } = overview([global("viewer")], { drift: { drift: [tampering], next: "c" } });
    await screen.findByText("These are the first 1,000 entries only.");
    expect(server.inputs("drift.list").map(({ query }) => query)).toEqual([{ limit: "1000" }]);
  });

  test("whose beginning is known of some entries tells the oldest of those", () => {
    const unknown = omit(laggard, "since");
    expect(kindsOf([unknown, laggard, unknown]).map(({ count, since }) => [count, since])).toEqual([
      [3, inMinutes(-20)],
    ]);
  });
});

/** Has every operation of the leader say that there is none. */
function lose(server: FakeServer): void {
  for (const name of ["replicas.health", "clusters.list", "drift.list"] as const) {
    server.on(name, () => refuse(503, "RZ-CP-004", "no leader"));
  }
}

describe("Ruralz Control", () => {
  test("shows the replicas' health and the Control Store version", async () => {
    overview([global("viewer")]);
    await screen.findByText("All 3 voters report to the leader with its process configuration.");
    const shown = await part("Ruralz Control");
    expect(rowsOf(shown.getByRole("table", { name: "Replicas" })).map(([name]) => name)).toEqual([
      "control-a",
      "control-b",
      "control-c",
    ]);
    expect(shown.getByText("Control Store version").nextElementSibling?.textContent).toBe("0.2");
  });

  test("without a leader says so once, and the other parts that they are not known", async () => {
    const server = withFleet(new FakeServer().signIn("ann", [global("viewer")]));
    lose(server);
    renderWith(<Overview />, server);
    await screen.findByText(/^No replica leads, so nobody can sign in/);
    expect(await screen.findAllByText("Not known while no replica leads.")).toHaveLength(2);
    expect(titles()).toEqual(["Environments", "Clusters", "Drift", "Ruralz Control"]);
  });

  test("that loses its leader says so once, and all parts stay with their time", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = overview([global("viewer")]);
    await screen.findByText(/^All 3 voters report/);
    await screen.findByText("No Rollout is under way.");
    lose(server);
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    await screen.findByText(/^No replica leads, so nobody can sign in.* What follows is from /);
    expect(screen.getAllByText(/^From .*, as no replica leads now\.$/)).toHaveLength(2);
    expect(screen.queryByText(/^All 3 voters report/)).toBeNull();
    screen.getByRole("table", { name: "Replicas" });
    screen.getByText("No Rollout is under way.");
    expect(titles()).toEqual([
      "Environments",
      "Clusters",
      "Rollouts under way",
      "Drift",
      "Ruralz Control",
    ]);
    server
      .on("replicas.health", () => healthOf(["a", "b"]))
      .on("clusters.list", () => ({ clusters: [] }))
      .on("drift.list", () => ({ drift: [] }));
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    await screen.findByText(/^All 2 voters report/);
    expect(screen.queryByText(/no replica leads/i)).toBeNull();
  });
});

test("a failure is told once for the Clusters and their Rollouts, which stay in view", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const { server } = overview([global("viewer")]);
  await screen.findByText("No Rollout is under way.");
  server.on("clusters.list", () => refuse(503, "RZ-CP-010", "busy"));
  await act(() => vi.advanceTimersByTimeAsync(liveEvery));
  const alert = await screen.findByRole("alert");
  expect(textOf(alert)).toContain("Reading the Clusters failed, this is from ");
  screen.getByText("No Rollout is under way.");
});

test("a user whose roles cover one Environment sees the parts that these roles read", async () => {
  overview([inEnvironment("viewer", "prod")]);
  await screen.findByText("No Rollout is under way.");
  expect(titles()).toEqual(["Environments", "Clusters", "Rollouts under way", "Drift"]);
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

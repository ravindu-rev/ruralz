// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen, within } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import type { Drift, Grant } from "../../api/schema.gen";
import { liveEvery } from "../../app/resource";
import { inMinutes } from "../../test/browser";
import { global, healthOf } from "../../test/data";
import { digestOf, fleetServer, inCluster, inEnvironment } from "../../test/fleet";
import { dialogOf, openConsole, rowsOf, tableOf, textOf } from "../../test/render";
import { refuse } from "../../test/server";

const caption = "Drift, critical first";
const operator = [inCluster("operator", "prod-eu"), global("viewer")];

/** Returns Drift of Node eu-1 of prod-eu, which runs another Revision than the assigned one. */
const laggard = (change: Partial<Drift> = {}): Drift => ({
  kind: "laggard",
  severity: "warning",
  cluster: "prod-eu",
  environment: "prod",
  nodeId: "eu-1",
  since: inMinutes(-3),
  digest: digestOf("b"),
  expected: digestOf("a"),
  detail: "the Node runs another Revision than the assigned one",
  ...change,
});

/** Opens the screen for dan with some grants. */
function drift(all: readonly Drift[], ...grants: Grant[]) {
  return openConsole(
    "/drift",
    fleetServer(...grants).on("drift.list", () => ({ drift: all })),
  );
}

const onHold = () =>
  healthOf(["a"], { hold: { since: inMinutes(-10), reason: "restore" } as const });

describe("Drift", () => {
  test("says what differs, where, why and what ends it", async () => {
    drift(
      [
        {
          kind: "git-divergence",
          severity: "critical",
          cluster: "prod-us",
          environment: "prod",
          since: inMinutes(-90),
          digest: digestOf("c"),
          expected: digestOf("a"),
          detail: "rollout 01J9ZK3M7Q8R2T4V6X8Y0A1B2C delivered commit 1 of git",
        },
        laggard({
          kind: "tampering",
          severity: "critical",
          code: "RZ-CFG-027",
          detail: "the Node's configuration failed its re-hash",
          quarantined: true,
        }),
        laggard(),
      ],
      global("viewer"),
    );
    expect(rowsOf(await tableOf(caption)).map((row) => row.slice(0, 5))).toEqual([
      [
        "Critical Git divergence",
        "Cluster prod-us",
        "Rollout 01J9ZK3M7Q8R2T4V6X8Y0A1B2C delivered commit 1 of git. It is only reported: it lasts until the change that the source promoted last is delivered again.",
        "Serves rev-ccccccccccccCopyPromoted last rev-aaaaaaaaaaaaCopyCompare them",
        "2026-12-22 12:30:00 1 h ago",
      ],
      [
        "Critical Local tampering",
        "Node eu-1Cluster prod-eu",
        "The Node's configuration failed its re-hash. RZ-CFG-027 QuarantinedA Snapshot replaces what the Node runs; another failure within 24 hours quarantines it.",
        "Runs rev-bbbbbbbbbbbbCopyAssigned rev-aaaaaaaaaaaaCopy",
        "2026-12-22 13:57:00 3 min ago",
      ],
      [
        "Warning Laggard",
        "Node eu-1Cluster prod-eu",
        "The Node runs another Revision than the assigned one. Ruralz Control delivers the assignment again, once, then quarantines the Node.",
        "Runs rev-bbbbbbbbbbbbCopyAssigned rev-aaaaaaaaaaaaCopy",
        "2026-12-22 13:57:00 3 min ago",
      ],
    ]);
    const compare = screen.getByRole("link", { name: "Compare them" });
    expect(compare.getAttribute("href")).toContain(`to=${encodeURIComponent(digestOf("c"))}`);
    // Only what the Environment certainly recorded leads to its page.
    expect(screen.getAllByRole("link", { name: "rev-aaaaaaaaaaaa" })).toHaveLength(3);
    expect(screen.queryByRole("link", { name: "rev-bbbbbbbbbbbb" })).toBeNull();
  });

  test.each<[string, Drift, string[]]>([
    [
      "a Node that refuses its assignment",
      laggard({
        code: "RZ-CFG-026",
        detail: `the Node runs another Revision than the assigned one, which it refused: RZ-CFG-026: ${digestOf("a")}:1:9 error RZ-CFG-026 Upstream/orders spec.tls: no such file`,
      }),
      [
        "Warning Laggard",
        "Node eu-1Cluster prod-eu",
        "The Node runs another Revision than the assigned one, which it refused: Upstream/orders spec.tls: no such file. RZ-CFG-026 Ruralz Control delivers the assignment again, once, then quarantines the Node.",
        "Runs rev-bbbbbbbbbbbbCopyAssigned rev-aaaaaaaaaaaaCopy",
      ],
    ],
    [
      "a failed build",
      {
        kind: "failed-build",
        severity: "warning",
        environment: "prod",
        since: inMinutes(-5),
        code: "RZ-CFG-009",
        detail: "building commit 1 of git failed",
      },
      [
        "Warning Failed build",
        "Environment prod",
        "Building commit 1 of git failed. RZ-CFG-009 The Environment keeps what it runs until a change of its source builds.",
        "",
      ],
    ],
    [
      "a Node that keeps another Last-Known-Good",
      laggard({ kind: "lkg", detail: "the Node keeps another Last-Known-Good" }),
      [
        "Warning Last-Known-Good",
        "Node eu-1Cluster prod-eu",
        "The Node keeps another Last-Known-Good. Ruralz Control promotes the Revision again with the Node's next heartbeat.",
        "Keeps rev-bbbbbbbbbbbbCopyPromoted rev-aaaaaaaaaaaaCopy",
      ],
    ],
    [
      "a Node of too low a schema level",
      laggard({
        kind: "schema-skew",
        code: "RZ-CFG-024",
        detail:
          "the Node serves schema level 1 of ruralz/v1alpha1 and its Cluster's Revision needs 2",
      }),
      [
        "Warning Schema skew",
        "Node eu-1Cluster prod-eu",
        "The Node serves schema level 1 of ruralz/v1alpha1 and its Cluster's Revision needs 2. RZ-CFG-024 The Node needs a newer ruralzd to serve what its Cluster runs.",
        "Runs rev-bbbbbbbbbbbbCopyNeeds to run rev-aaaaaaaaaaaaCopy",
      ],
    ],
    [
      "a Node whose binary is outside the version skew policy",
      {
        kind: "version-skew",
        severity: "warning",
        cluster: "prod-eu",
        environment: "prod",
        nodeId: "eu-1",
        detail: "the Node's binary 0.4 is newer than the Control Store version 0.2",
      },
      [
        "Warning Version skew",
        "Node eu-1Cluster prod-eu",
        "The Node's binary 0.4 is newer than the Control Store version 0.2. Nodes run the minor version of Ruralz Control or the one before, and none newer than the Control Store version.",
        "",
      ],
    ],
    [
      "a replica with another process configuration",
      {
        kind: "process-configuration",
        severity: "warning",
        serverId: "control-b",
        digest: digestOf("7"),
        expected: digestOf("8"),
        detail: "replica control-b applies another process configuration than the leader",
      },
      [
        "Warning Another process configuration",
        "Replica control-b",
        "Replica control-b applies another process configuration than the leader. It lasts until the replica starts with the leader's configuration, or the leader with this one.",
        "Applies sha256:777777777777…CopyThe leader applies sha256:888888888888…Copy",
      ],
    ],
  ])("shows %s", async (_, one, want) => {
    drift([one], global("viewer"));
    const [row] = rowsOf(await tableOf(caption));
    expect(row?.slice(0, 4)).toEqual(want);
  });

  test("leads to the replicas and offers nothing for what is no Node", async () => {
    drift(
      [
        {
          kind: "process-configuration",
          severity: "warning",
          serverId: "control-b",
          detail: "replica control-b applies another process configuration than the leader",
        },
      ],
      ...operator,
    );
    const link = await screen.findByRole("link", { name: "control-b" });
    expect(link.getAttribute("href")).toBe("/console/settings/replicas");
    expect(screen.queryByRole("button", { name: /^(Re-deliver|Quarantine)/ })).toBeNull();
  });

  test("says when there is none", async () => {
    drift([], global("viewer"));
    await screen.findByText("Nothing differs from what its sources say.");
  });

  test("comes page by page and is read again every ten seconds", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = fleetServer(global("viewer")).on("drift.list", ({ query }) =>
      query?.cursor === undefined
        ? { drift: [laggard()], next: "1/laggard" }
        : { drift: [laggard({ nodeId: "eu-2" })] },
    );
    const { user } = openConsole("/drift", server);
    await tableOf(caption);
    await user.click(screen.getByRole("button", { name: "Show more" }));
    await screen.findByRole("link", { name: "eu-2" });
    server.on("drift.list", () => ({ drift: [] }));
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    screen.getByText("Nothing differs from what its sources say.");
  });

  test("cannot be read while no replica leads", async () => {
    const { server } = drift([], global("viewer"));
    server.on("drift.list", () => refuse(503, "RZ-CP-004", "no leader"));
    await screen.findByText(/^No replica leads/);
  });
});

describe("acting on a Node", () => {
  test("delivers its assignment again and reads the Drift again", async () => {
    const { user, server } = drift([laggard({ quarantined: true })], ...operator);
    server.on("drift.act", () => {
      server.on("drift.list", () => ({ drift: [] }));
      return undefined;
    });
    await user.click(await screen.findByRole("button", { name: "Re-deliver to eu-1" }));
    const dialog = await dialogOf("Re-deliver to Node eu-1");
    dialog.getByText(
      "The Node receives what it is assigned in Cluster prod-eu again, as a Snapshot that replaces its whole configuration. This ends its quarantine.",
    );
    await user.click(dialog.getByRole("button", { name: "Re-deliver" }));
    await screen.findByText("Node eu-1 receives its assignment again.");
    await screen.findByText("Nothing differs from what its sources say.");
    expect(server.inputs("drift.act")).toMatchObject([
      { body: { nodeId: "eu-1", action: "redeliver" } },
    ]);
  });

  test("quarantines it, with a reason", async () => {
    const { user, server } = drift([laggard()], ...operator);
    server.on("drift.act", () => undefined);
    await user.click(await screen.findByRole("button", { name: "Quarantine eu-1" }));
    const dialog = await dialogOf("Quarantine Node eu-1");
    dialog.getByText(
      "The Node keeps what it runs and serves with it, but receives no assignment and counts toward no Rollout, until the next assignment of Cluster prod-eu or a re-delivery.",
    );
    await user.type(dialog.getByLabelText("Reason, optional"), "disk full");
    await user.click(dialog.getByRole("button", { name: "Quarantine" }));
    await screen.findByText("Node eu-1 is quarantined.");
    expect(server.inputs("drift.act")[0]?.body).toEqual({
      nodeId: "eu-1",
      action: "quarantine",
      reason: "disk full",
    });
  });

  test("quarantines it without a reason too, and says why it failed", async () => {
    const { user, server } = drift([laggard()], ...operator);
    server.on("drift.act", () => refuse(409, "RZ-CP-008", "Node eu-1 is revoked"));
    await user.click(await screen.findByRole("button", { name: "Quarantine eu-1" }));
    const dialog = await dialogOf("Quarantine Node eu-1");
    await user.click(dialog.getByRole("button", { name: "Quarantine" }));
    expect(textOf(await dialog.findByRole("alert"))).toContain("Node eu-1 is revoked.");
    expect(server.inputs("drift.act")[0]?.body).toEqual({ nodeId: "eu-1", action: "quarantine" });
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  test("needs the operator role where the Node is", async () => {
    drift([laggard()], inEnvironment("operator", "dev"), global("viewer"));
    for (const name of ["Re-deliver to eu-1", "Quarantine eu-1"]) {
      await screen.findByRole("button", {
        name,
        description: "Needs the operator role for Cluster prod-eu or Environment prod.",
      });
    }
  });

  test("quarantines nothing twice", async () => {
    drift([laggard({ quarantined: true })], ...operator);
    const table = within(await tableOf(caption));
    table.getByRole("button", {
      name: "Quarantine eu-1",
      description: "The Node is quarantined already.",
    });
    table.getByRole("button", { name: "Re-deliver to eu-1", description: "" });
  });

  test("delivers nothing during the restore hold, but quarantines", async () => {
    const { server } = drift([laggard()], ...operator);
    server.on("replicas.health", onHold);
    await screen.findByText(
      "The restore hold is on, so Ruralz Control reports Drift and delivers nothing against it.",
    );
    screen.getByRole("button", {
      name: "Re-deliver to eu-1",
      description: "The restore hold is on: an admin confirms it in Settings first.",
    });
    screen.getByRole("button", { name: "Quarantine eu-1", description: "" });
  });
});

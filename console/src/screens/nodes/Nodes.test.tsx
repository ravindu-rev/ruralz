// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import type { EnrollmentToken, Grant, Node, NodeStatus } from "../../api/schema.gen";
import { liveEvery } from "../../app/resource";
import { inMinutes } from "../../test/browser";
import { global, healthOf } from "../../test/data";
import {
  clusterOf,
  digestOf,
  fleetServer,
  inCluster,
  inEnvironment,
  nodeOf,
  omit,
  rolloutOf,
} from "../../test/fleet";
import { dialogOf, factsOf, openConsole, rowsOf, tableOf, textOf } from "../../test/render";
import { refuse } from "../../test/server";

const { nodeId } = nodeOf();
const caption = "Nodes, newest first";
const securityAdmin = [inCluster("security-admin", "prod-eu"), global("viewer")];

describe("the Nodes", () => {
  test("are listed with what each runs, its version and its readiness", async () => {
    const server = fleetServer(global("viewer")).on("nodes.list", () => ({
      nodes: [
        nodeOf(),
        nodeOf(
          {
            nodeId: "01J9ZK3M7Q8R2T4V6X8Y0A1N02",
            state: "quarantined",
            quarantine: { reason: "operator", detail: "disk full", by: "bo", at: inMinutes(-5) },
          },
          {
            ready: false,
            activeDigest: digestOf("c"),
            lkgDigest: digestOf("b"),
            binaryVersion: "",
          },
        ),
        omit(nodeOf({ nodeId: "01J9ZK3M7Q8R2T4V6X8Y0A1N03", state: "disconnected" }), "status"),
        omit(nodeOf({ nodeId: "01J9ZK3M7Q8R2T4V6X8Y0A1N06", state: "revoked" }), "status"),
        omit(nodeOf({ nodeId: "01J9ZK3M7Q8R2T4V6X8Y0A1N07", state: "expired" }), "status"),
        {
          ...nodeOf({ nodeId: "01J9ZK3M7Q8R2T4V6X8Y0A1N04", state: "disconnected" }),
          status: omit(
            { ...statusOf(nodeOf()), connected: false, lastSeen: inMinutes(-7) },
            "activeDigest",
            "lkgDigest",
          ),
        },
        nodeOf(
          { nodeId: "01J9ZK3M7Q8R2T4V6X8Y0A1N05" },
          {
            nack: {
              assignment: { storeEpoch: "e", assignmentSeq: 8, digest: digestOf("c") },
              code: "RZ-CFG-026",
              deterministic: false,
              at: inMinutes(-1),
              count: 3,
            },
          },
        ),
      ],
    }));
    openConsole("/nodes", server);
    expect(rowsOf(await tableOf(caption))).toEqual([
      [
        nodeId,
        "prod-eu",
        "Connected",
        "rev-aaaaaaaaaaaaCopy",
        "0.2.0ruralz/v1alpha1 level 2",
        "Connected and ready",
        "2026-12-22 14:00:00 just now",
      ],
      [
        "01J9ZK3M7Q8R2T4V6X8Y0A1N02",
        "prod-eu",
        "QuarantinedOperator bo quarantined it: disk full.",
        "rev-ccccccccccccCopyLast-Known-Good rev-bbbbbbbbbbbbCopy",
        "Unknownruralz/v1alpha1 level 2",
        "Connected, not ready",
        "2026-12-22 14:00:00 just now",
      ],
      ["01J9ZK3M7Q8R2T4V6X8Y0A1N03", "prod-eu", "Disconnected", "", "", "Not reported yet", ""],
      ["01J9ZK3M7Q8R2T4V6X8Y0A1N06", "prod-eu", "Revoked", "", "", "", ""],
      ["01J9ZK3M7Q8R2T4V6X8Y0A1N07", "prod-eu", "Expired", "", "", "", ""],
      [
        "01J9ZK3M7Q8R2T4V6X8Y0A1N04",
        "prod-eu",
        "Disconnected",
        "No Revision",
        "0.2.0ruralz/v1alpha1 level 2",
        "Not connected",
        "2026-12-22 13:53:00 7 min ago",
      ],
      [
        "01J9ZK3M7Q8R2T4V6X8Y0A1N05",
        "prod-eu",
        "ConnectedNACK RZ-CFG-026",
        "rev-aaaaaaaaaaaaCopy",
        "0.2.0ruralz/v1alpha1 level 2",
        "Connected and ready",
        "2026-12-22 14:00:00 just now",
      ],
    ]);
    expect(screen.getByRole("link", { name: nodeId }).getAttribute("href")).toBe(
      `/console/nodes/${nodeId}`,
    );
  });

  test("are filtered by Cluster and state, in the address, and come page by page", async () => {
    const server = fleetServer(global("viewer")).on("nodes.list", ({ query }) => {
      if (query?.state !== undefined) {
        return { nodes: [] };
      }
      return query?.cursor === undefined
        ? { nodes: [nodeOf()], next: nodeId }
        : { nodes: [nodeOf({ nodeId: "01J9ZK3M7Q8R2T4V6X8Y0A1N00" })] };
    });
    const { user } = openConsole("/nodes?cluster=prod-eu", server);
    await tableOf(caption);
    screen.getByText("There are Nodes that enrolled earlier.");
    await user.click(screen.getByRole("button", { name: "Show more" }));
    await screen.findByRole("link", { name: "01J9ZK3M7Q8R2T4V6X8Y0A1N00" });
    await user.selectOptions(screen.getByLabelText("State"), "Lagging");
    await screen.findByText("No Node matches.");
    expect(window.location.search).toBe("?cluster=prod-eu&state=lagging");
    expect(server.inputs("nodes.list").map(({ query }) => query)).toEqual([
      { cluster: "prod-eu" },
      { cluster: "prod-eu", cursor: nodeId },
      { cluster: "prod-eu", state: "lagging" },
    ]);
    await user.selectOptions(screen.getByLabelText("Cluster"), "Any Cluster");
    expect(window.location.search).toBe("?state=lagging");
  });

  test("say when there is none", async () => {
    const server = fleetServer(global("viewer")).on("nodes.list", () => ({ nodes: [] }));
    openConsole("/nodes", server);
    await screen.findByText("No Node is enrolled, or your roles cover none.");
  });

  test("cannot be read while no replica leads", async () => {
    const server = fleetServer(global("viewer")).on("nodes.list", () =>
      refuse(503, "RZ-CP-004", "no leader"),
    );
    openConsole("/nodes", server);
    await screen.findByText(/^No replica leads/);
  });
});

/** Returns what a Node reported. */
function statusOf({ status }: Node): NodeStatus {
  if (status === undefined) {
    throw new Error("the Node reported nothing");
  }
  return status;
}

describe("enrolling a Node", () => {
  const minted: EnrollmentToken = {
    id: "01J9ZK3M7Q8R2T4V6X8Y0A1T09",
    cluster: "prod-eu",
    token: "rznode1.eyJjbHVzdGVyIjoicHJvZC1ldSJ9",
    expires: inMinutes(60),
    serverCaFingerprint: digestOf("1"),
    trustRootFingerprint: digestOf("2"),
  };
  const list = (...grants: Grant[]) =>
    fleetServer(...grants)
      .on("nodes.list", () => ({ nodes: [] }))
      .on("clusters.list", () => ({ clusters: [clusterOf("prod-eu"), clusterOf("prod-us")] }));

  test("mints a token for a Cluster and shows it once, without storing it", async () => {
    const server = list(...securityAdmin).on("enrollment-tokens.create", () => minted);
    const { user } = openConsole("/nodes", server);
    await user.click(await screen.findByRole("button", { name: "Enroll a Node" }));
    const dialog = await dialogOf("Enroll a Node");
    // Only the Clusters that the role covers are there to choose from.
    const field = await dialog.findByLabelText("Cluster");
    expect([...field.querySelectorAll("option")].map(textOf)).toEqual([
      "Choose a Cluster",
      "prod-eu",
    ]);
    await user.click(dialog.getByRole("button", { name: "Mint a token" }));
    dialog.getByText("Choose a Cluster.");
    await user.selectOptions(field, "prod-eu");
    await user.click(dialog.getByRole("button", { name: "Mint a token" }));
    const shown = await dialogOf("Enroll a Node into Cluster prod-eu");
    shown.getByText(minted.token);
    shown.getByText("RURALZ_CONFIG=ruralz-control://HOST:8091");
    shown.getByText("RURALZ_ENROLLMENT_TOKEN_FILE=/PATH/TO/FILE");
    expect(textOf(shown.getByText(/^This enrollment token admits one Node/))).toBe(
      "This enrollment token admits one Node, until 2026-12-22 15:00:00 in 1 h. It is shown only now.",
    );
    expect(factsOf()).toEqual({
      "Server CA": "sha256:111111111111…Copy",
      "Trust root": "sha256:222222222222…Copy",
      "Token ID in the audit log": minted.id,
    });
    await user.click(shown.getByRole("button", { name: "Copy enrollment token" }));
    expect(await navigator.clipboard.readText()).toBe(minted.token);
    expect(JSON.stringify([localStorage, sessionStorage])).not.toContain("rznode1");
    await user.click(shown.getByRole("button", { name: "Done" }));
    expect(screen.queryByText(minted.token)).toBeNull();
    expect(server.inputs("enrollment-tokens.create")).toMatchObject([
      { body: { cluster: "prod-eu" } },
    ]);
  });

  test("begins with the Cluster that the list shows, where the role covers it", async () => {
    const { user } = openConsole(
      "/nodes?cluster=prod-us",
      list(inEnvironment("security-admin", "prod"), global("viewer")),
    );
    await user.click(await screen.findByRole("button", { name: "Enroll a Node" }));
    const field = await (
      await dialogOf("Enroll a Node")
    ).findByLabelText<HTMLSelectElement>("Cluster");
    expect(field.value).toBe("prod-us");
  });

  test("does not begin with a Cluster that the role does not cover", async () => {
    const { user } = openConsole("/nodes?cluster=prod-us", list(...securityAdmin));
    await user.click(await screen.findByRole("button", { name: "Enroll a Node" }));
    const field = await (
      await dialogOf("Enroll a Node")
    ).findByLabelText<HTMLSelectElement>("Cluster");
    expect(field.value).toBe("");
  });

  test("says when a full Cluster takes one again", async () => {
    const server = list(...securityAdmin).on("enrollment-tokens.create", () =>
      refuse(503, "RZ-CP-010", "Cluster prod-eu minted its quota of 1000 Enrollment tokens", {
        retryAfter: 720,
      }),
    );
    const { user } = openConsole("/nodes?cluster=prod-eu", server);
    await user.click(await screen.findByRole("button", { name: "Enroll a Node" }));
    const dialog = await dialogOf("Enroll a Node");
    await user.click(await dialog.findByRole("button", { name: "Mint a token" }));
    expect(textOf(await dialog.findByRole("alert"))).toBe(
      "Cluster prod-eu minted its quota of 1000 Enrollment tokens. Try again in 12 min. RZ-CP-010, request r-1",
    );
    expect(dialog.queryByRole("link")).toBeNull();
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  test("leads to the keys before the first anchor set", async () => {
    const server = list(...securityAdmin).on("enrollment-tokens.create", () =>
      refuse(503, "RZ-CP-014", "no trust root and anchor set yet: upload an anchor set first"),
    );
    const { user } = openConsole("/nodes?cluster=prod-eu", server);
    await user.click(await screen.findByRole("button", { name: "Enroll a Node" }));
    const dialog = await dialogOf("Enroll a Node");
    await user.click(await dialog.findByRole("button", { name: "Mint a token" }));
    const link = await dialog.findByRole("link", { name: "Keys in Settings" });
    expect(link.getAttribute("href")).toBe("/console/settings/keys");
  });

  test("needs the security-admin role somewhere", async () => {
    openConsole("/nodes", list(global("operator")));
    await screen.findByRole("button", {
      name: "Enroll a Node",
      description: "Needs the security-admin role.",
    });
  });
});

/** Opens the page of a Node for dan with some grants. */
function node(one: Node, ...grants: Grant[]) {
  return openConsole(
    `/nodes/${nodeId}`,
    fleetServer(...grants).on("nodes.get", () => one),
  );
}

describe("a Node", () => {
  test("shows who it is, what it runs and what it acknowledged", async () => {
    node(
      nodeOf(
        {},
        { counters: { [rolloutOf().id]: { requests: 2_000, serverErrors: 1, rejections: 3 } } },
      ),
      global("viewer"),
    );
    await screen.findByRole("heading", { level: 1, name: `Node ${nodeId}` });
    await tableOf("Requests that the Node served with each Rollout's Revision");
    expect(factsOf()).toEqual({
      State: "ConnectedA replica holds its connection.",
      Cluster: "prod-eu of Environment prod",
      Enrolled: "2026-12-18 10:00:00 4 days ago",
      "Admitted by": "Enrollment token 01J9ZK3M7Q8R2T4V6X8Y0A1T01",
      "Certificate expires": "2027-01-19 08:40:00 in 27 days",
      Connection: "Connected and readyThrough control-a since 2026-12-22 12:20:00 1 h ago",
      Runs: "rev-aaaaaaaaaaaaCopySigned by key sha256:555555555555…Copy",
      "Last-Known-Good": "rev-aaaaaaaaaaaaCopySigned by key sha256:555555555555…Copy",
      Version: "0.2.0",
      "Schema levels": "ruralz/v1alpha1 level 2",
      Assigned: "rev-aaaaaaaaaaaaCopyAssignment 7 of epoch 2026-12-01T09:00:00.000000001Z",
      Delivery: "Settled",
      Acknowledged: "rev-aaaaaaaaaaaaCopyAssignment 7 of epoch 2026-12-01T09:00:00.000000001Z",
      "Anchor set": "Version 2026-12-01T09:00:00.000000001Z",
      Revocations: "Acknowledged up to sequence 12",
    });
    expect(rowsOf(screen.getByRole("table"))).toEqual([
      [rolloutOf().id, "2,000", "1 (0.05%)", "3"],
    ]);
    screen.getByRole("link", { name: "All Nodes" });
  });

  test("shows what it refused, what failed on it and what it still serves", async () => {
    const assignment = {
      storeEpoch: "2026-12-01T09:00:00Z",
      assignmentSeq: 8,
      digest: digestOf("c"),
    };
    node(
      nodeOf(
        {
          state: "quarantined",
          admission: "system:serviceaccount:edge:ruralzd",
          quarantine: {
            reason: "nack",
            detail: "it refused the Revision with RZ-CFG-010",
            at: inMinutes(-5),
          },
        },
        {
          draining: true,
          delivery: "lagging",
          owed: assignment,
          nack: {
            assignment,
            code: "RZ-CFG-010",
            deterministic: true,
            detail: "Upstream orders has no Target",
            at: inMinutes(-6),
            count: 2,
          },
          redeliveredAt: inMinutes(-9),
          rehashFailures: 1,
          rehashFailedAt: inMinutes(-8),
          revokedKeysServed: [{ issuer: "https://idp.example", kid: "k1" }],
          revokedKeysCut: true,
        },
      ),
      global("viewer"),
    );
    await screen.findByRole("heading", { name: "What it is assigned" });
    expect(factsOf()).toMatchObject({
      State:
        "QuarantinedIt keeps what it runs and receives no assignment, until the next one of its Cluster or a re-delivery.",
      Quarantined: "It refused the Revision with RZ-CFG-010.2026-12-22 13:55:00 5 min ago",
      "Admitted by": "Kubernetes service account system:serviceaccount:edge:ruralzd",
      Connection: "Connected, drainingThrough control-a since 2026-12-22 12:20:00 1 h ago",
      Assigned: "rev-ccccccccccccCopyAssignment 8 of epoch 2026-12-01T09:00:00Z",
      Delivery: "Not answered, nor its retries",
      Refused:
        "NACK Upstream orders has no Target. RZ-CFG-010It says that the Revision always fails so, and is sent it no more.2 times, last 2026-12-22 13:54:00 6 min ago",
      "Re-delivery ordered": "2026-12-22 13:51:00 9 min ago",
      "Failed re-hashes": "1 time since it connected, last 2026-12-22 13:52:00 8 min ago",
      "Revoked keys still served": "k1 of https://idp.exampleAnd more, which it did not name.",
    });
    expect(screen.queryByRole("table")).toBeNull();
  });

  test("that refuses for a while is sent its assignment again", async () => {
    const assignment = { storeEpoch: "e", assignmentSeq: 8, digest: digestOf("c") };
    node(
      nodeOf(
        {},
        {
          nack: {
            assignment,
            code: "RZ-CFG-033",
            deterministic: false,
            at: inMinutes(-6),
            count: 1,
          },
        },
      ),
      global("viewer"),
    );
    await screen.findByText("It is sent the Revision again.");
  });

  test("that runs, keeps and accepted nothing says so", async () => {
    const one = nodeOf({ state: "disconnected" });
    node(
      {
        ...one,
        status: omit(
          { ...statusOf(one), connected: false, lastSeen: inMinutes(-7), binaryVersion: "" },
          "activeDigest",
          "activeSigningKeyId",
          "lkgDigest",
          "lkgSigningKeyId",
          "owed",
          "acked",
          "anchorSetVersion",
        ),
      },
      global("viewer"),
    );
    await screen.findByRole("heading", { name: "What it runs" });
    expect(factsOf()).toMatchObject({
      Connection: "Not connectedLast seen by control-a 2026-12-22 13:53:00 7 min ago",
      Runs: "No Revision",
      "Last-Known-Good": "None kept",
      Version: "It names none",
      Assigned: "Nothing",
      Acknowledged: "Nothing",
      "Anchor set": "None accepted",
    });
  });

  test("that has not reported to the leader says what is unknown, and is read again", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = node(omit(nodeOf({ state: "disconnected" }), "status"), global("viewer"));
    await screen.findByText(
      "It has not reported to the replica that leads now, so what it runs is unknown.",
    );
    server.on("nodes.get", () => nodeOf());
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    screen.getByRole("heading", { name: "What it runs" });
  });

  test("is acted on by an operator as Drift is", async () => {
    const { user, server } = node(nodeOf(), inCluster("operator", "prod-eu"), global("viewer"));
    server.on("drift.act", () => undefined);
    await user.click(await screen.findByRole("button", { name: `Quarantine ${nodeId}` }));
    const dialog = await dialogOf(`Quarantine Node ${nodeId}`);
    await user.click(dialog.getByRole("button", { name: "Quarantine" }));
    await screen.findByText(`Node ${nodeId} is quarantined.`);
    expect(server.inputs("drift.act")).toMatchObject([{ body: { nodeId, action: "quarantine" } }]);
    screen.getByRole("button", {
      name: "Revoke",
      description: "Needs the security-admin role for Cluster prod-eu or Environment prod.",
    });
  });

  test("receives nothing during the restore hold", async () => {
    const { server } = node(nodeOf(), global("operator"));
    server.on("replicas.health", () =>
      healthOf(["a"], { hold: { since: inMinutes(-10), reason: "restore" } as const }),
    );
    await screen.findByRole("button", {
      name: `Re-deliver to ${nodeId}`,
      description: "The restore hold is on: an admin confirms it in Settings first.",
    });
  });
});

describe("revoking a Node", () => {
  test("takes its ID, says that nothing takes it back, and leaves nothing to do", async () => {
    const { user, server } = node(nodeOf(), ...securityAdmin);
    server.on("nodes.revoke", () => {
      const revoked = nodeOf({ state: "revoked", revokedAt: inMinutes(0) });
      server.on("nodes.get", () => revoked);
      return revoked;
    });
    await user.click(await screen.findByRole("button", { name: "Revoke" }));
    const dialog = await dialogOf(`Revoke Node ${nodeId}`);
    dialog.getByText(/^Its connection to Ruralz Control ends within a second/);
    dialog.getByText("It keeps serving what it runs until you stop it.");
    await user.click(dialog.getByRole("button", { name: "Revoke" }));
    dialog.getByText(`Type ${nodeId} exactly.`);
    await user.type(dialog.getByLabelText(`Type ${nodeId} to confirm`), nodeId);
    await user.click(dialog.getByRole("button", { name: "Revoke" }));
    await screen.findByText(`Revoked Node ${nodeId}.`);
    await screen.findByText("Its connections are refused for good.");
    expect(factsOf()["Revoked"]).toBe("2026-12-22 14:00:00 just now");
    expect(server.inputs("nodes.revoke")).toMatchObject([{ path: { nodeId } }]);
    for (const name of ["Revoke", `Quarantine ${nodeId}`, `Re-deliver to ${nodeId}`]) {
      expect(screen.queryByRole("button", { name })).toBeNull();
    }
  });

  test("is offered for one that has to enroll again, which receives nothing", async () => {
    node(nodeOf({ state: "expired" }), ...securityAdmin);
    await screen.findByRole("button", { name: "Revoke", description: "" });
    expect(screen.queryByRole("button", { name: `Re-deliver to ${nodeId}` })).toBeNull();
  });

  test("that fails says why in the dialog", async () => {
    const { user, server } = node(nodeOf(), ...securityAdmin);
    server.on("nodes.revoke", () => refuse(503, "RZ-CP-004", "no replica leads"));
    await user.click(await screen.findByRole("button", { name: "Revoke" }));
    const dialog = await dialogOf(`Revoke Node ${nodeId}`);
    await user.type(dialog.getByLabelText(`Type ${nodeId} to confirm`), nodeId);
    await user.click(dialog.getByRole("button", { name: "Revoke" }));
    expect(textOf(await dialog.findByRole("alert"))).toContain("No replica leads.");
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
  });
});

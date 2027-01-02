// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, fireEvent, screen, within } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import type { ControlStore, ReplicaHealth, Replicas } from "../../api/schema.gen";
import { settleAfter } from "../../app/resource";
import { inMinutes } from "../../test/browser";
import { global, healthOf, relayOf, replicaOf } from "../../test/data";
import { clusterOf } from "../../test/fleet";
import { dialogOf, factsOf, giveCode, openConsole, rowsOf, textOf } from "../../test/render";
import { FakeServer, refuse } from "../../test/server";
import { digestText } from "../../ui/Digest";

const digest = `sha256:${"ab".repeat(32)}`;

/** Returns what an admin reads of the replicas that a health names. */
function membersOf({ replicas }: ReplicaHealth): Replicas {
  return {
    replicas: replicas.map((replica, index) => ({
      ...replica,
      address: `${replica.serverId}.example:8092`,
      appliedIndex: 100 + index,
      snapshotIndex: 90,
      configDigest: digest,
    })),
  };
}

const store: ControlStore = {
  version: "0.2",
  replicas: [
    { serverId: "control-a", reported: true, binaryVersion: "0.2.0", snapshotIndex: 90 },
    { serverId: "control-b", reported: false },
  ],
  ready: false,
  blockers: [],
};

/** Opens a part of Settings with some replicas, for an admin or a viewer. */
function settings(part: string, role: "admin" | "viewer", health = healthOf(["a", "b", "c"])) {
  const server = new FakeServer()
    .signIn("ann", [global(role)])
    .on("replicas.health", () => health)
    .on("replicas.list", () => membersOf(health))
    .on("control-store.get", () => store);
  return openConsole(`/settings/${part}`, server);
}

/** Returns the dialog of a name once it is open. */

describe("the replicas", () => {
  test("are shown to a viewer without what only an admin reads or does", async () => {
    const { server } = settings("", "viewer");
    await screen.findByRole("table", { name: "Replicas" });
    screen.getByRole("link", { name: "Replicas", current: "page" });
    const main = within(screen.getByRole("main"));
    expect(main.queryAllByRole("button")).toEqual([]);
    expect(server.inputs("replicas.list")).toEqual([]);
  });

  test("have details for an admin", async () => {
    const { user } = settings("replicas", "admin");
    await user.click(await screen.findByRole("button", { name: "Details of control-b" }));
    const facts = screen.getAllByRole("definition").map(textOf);
    expect(facts.slice(0, 4)).toEqual([
      "control-b.example:8092",
      "101",
      "90",
      "sha256:abababababab…Copy",
    ]);
  });

  test("have details without the indexes that one has not reported", async () => {
    const { user, server } = settings("replicas", "admin");
    const address = "control-b.example:8092";
    server.on("replicas.list", () => ({ replicas: [{ ...replicaOf("b"), address }] }));
    await user.click(await screen.findByRole("button", { name: "Details of control-b" }));
    expect(screen.getAllByRole("definition").map(textOf).slice(0, 3)).toEqual([
      address,
      "Unknown",
      "None",
    ]);
  });

  test("that joined since the list was read have no details yet", async () => {
    const { user, server } = settings("replicas", "admin");
    server.on("replicas.list", () => ({ replicas: [] }));
    await user.click(await screen.findByRole("button", { name: "Details of control-b" }));
    screen.getByText("It has just joined or left.");
    expect(screen.queryByRole("button", { name: "Remove control-b" })).toBeNull();
  });

  test("join with a token that is shown once with its commands", async () => {
    const { user, server } = settings("replicas", "admin");
    server.on("replicas.create", () => ({
      token: "rzjoin1.abc",
      peer: "control-a.example:8092",
      expires: inMinutes(60),
      role: "replica" as const,
    }));
    await user.click(await screen.findByRole("button", { name: "Add a replica or relay" }));
    const form = await dialogOf("Add a replica or relay");
    expect(form.queryByRole("group", { name: "Clusters that it serves" })).toBeNull();
    await user.click(form.getByRole("button", { name: "Mint a token" }));
    const dialog = await dialogOf("Add a replica");
    expect(server.inputs("replicas.create")).toMatchObject([{ body: { role: "replica" } }]);
    dialog.getByText("rzjoin1.abc");
    dialog.getByText(
      "ruralz control join --peer control-a.example:8092 --advertise HOST:8092 --join-token-file FILE",
    );
    dialog.getByText("ruralz control serve");
    await user.click(dialog.getByRole("button", { name: "Done" }));
    expect(screen.queryByText("rzjoin1.abc")).toBeNull();
    expect(server.calls.at(-1)?.name).toBe("replicas.list");
  });

  test("say why no token was minted", async () => {
    const { user, server } = settings("replicas", "admin");
    server.on("replicas.create", () => refuse(503, "RZ-CP-004", "no leader"));
    await user.click(await screen.findByRole("button", { name: "Add a replica or relay" }));
    const dialog = await dialogOf("Add a replica or relay");
    await user.click(dialog.getByRole("button", { name: "Mint a token" }));
    expect(textOf(await dialog.findByRole("alert"))).toBe(
      "Minting a join token failed. No leader. RZ-CP-004, request r-1",
    );
  });
});

describe("the regional relays", () => {
  const health = healthOf(["a", "b", "c", relayOf("eu")]);

  /** Opens the form that mints a join token, for a relay, in a deployment of some Clusters. */
  async function relayForm(clusters = ["prod-eu", "prod-us", "shop-eu"]) {
    const page = settings("replicas", "admin", health);
    page.server.on("clusters.list", () => ({ clusters: clusters.map((name) => clusterOf(name)) }));
    await page.user.click(await screen.findByRole("button", { name: "Add a replica or relay" }));
    const form = await dialogOf("Add a replica or relay");
    await page.user.selectOptions(form.getByLabelText("Role"), "relay");
    await form.findByRole("group", { name: "Clusters that it serves" });
    return { ...page, form };
  }

  test("join with a token that names their Clusters", async () => {
    const { user, server, form } = await relayForm();
    server.on("replicas.create", () => ({
      token: "rzjoin1.def",
      peer: "control-a.example:8092",
      expires: inMinutes(60),
      role: "relay" as const,
      clusters: ["prod-eu", "shop-eu"],
    }));
    await user.click(form.getByLabelText("prod-eu"));
    await user.click(form.getByLabelText("shop-eu"));
    await user.click(form.getByRole("button", { name: "Mint a token" }));
    const dialog = await dialogOf("Add a regional relay");
    expect(server.inputs("replicas.create")).toMatchObject([
      { body: { role: "relay", clusters: ["prod-eu", "shop-eu"] } },
    ]);
    dialog.getByText(/^This join token admits one regional relay of prod-eu and shop-eu, until/);
    dialog.getByText(
      "ruralz control join --peer control-a.example:8092 --advertise HOST:8091 --join-token-file FILE",
    );
  });

  test("need a Cluster each, before anything is asked of Ruralz Control", async () => {
    const { user, server, form } = await relayForm();
    await user.click(form.getByRole("button", { name: "Mint a token" }));
    form.getByText("Choose at least one Cluster.");
    expect(server.inputs("replicas.create")).toEqual([]);
  });

  test("have at most as many Clusters as Ruralz Control takes", async () => {
    const clusters = Array.from({ length: 101 }, (_, index) => `prod-${index}`);
    const { user, server, form } = await relayForm(clusters);
    for (const box of form.getAllByRole("checkbox")) {
      fireEvent.click(box);
    }
    await user.click(form.getByRole("button", { name: "Mint a token" }));
    form.getByText("Choose at most 100 Clusters.");
    expect(server.inputs("replicas.create")).toEqual([]);
  });

  test("have details of their own for an admin", async () => {
    const { user } = settings("replicas", "admin", health);
    await user.click(await screen.findByRole("button", { name: "Details of relay-eu" }));
    const facts = factsOf();
    expect(facts["Address for its Nodes"]).toBe("relay-eu.example:8092");
    expect(facts["Applied index"]).toBe("103");
    expect(facts).not.toHaveProperty("Snapshot index");
  });

  test("are taken off with their typed server ID and a code", async () => {
    const page = settings("replicas", "admin", health);
    const { user, server } = page;
    server.on("replicas.delete", () => undefined);
    await user.click(await screen.findByRole("button", { name: "Remove relay-eu" }));
    const dialog = await dialogOf("Remove a regional relay");
    expect(textOf(dialog.getByText(/gets nothing more from this deployment/))).toMatch(
      /^The relay at relay-eu\.example:8092 gets nothing more/,
    );
    await user.type(dialog.getByLabelText("Type relay-eu to confirm"), "relay-eu{Enter}");
    await giveCode(page);
    await screen.findByText("Removed regional relay relay-eu.");
    expect(server.inputs("replicas.delete")).toMatchObject([{ path: { serverId: "relay-eu" } }]);
  });
});

describe("transferring leadership", () => {
  test("moves it off the leader and reads the replicas again", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { user, server } = settings("replicas", "admin");
    server.on("replicas.transfer", () => undefined);
    await screen.findByRole("table", { name: "Replicas" });
    expect(screen.getAllByRole("button", { name: /^Transfer leadership/ })).toHaveLength(1);
    await user.click(screen.getByRole("button", { name: "Transfer leadership off control-a" }));
    const dialog = await dialogOf("Transfer leadership");
    const after = healthOf(["b", "a", "c"]);
    server.on("replicas.health", () => after).on("replicas.list", () => membersOf(after));
    await user.click(dialog.getByRole("button", { name: "Transfer leadership" }));
    await screen.findByText("Another replica leads now.");
    expect(server.inputs("replicas.transfer")).toMatchObject([{ path: { serverId: "control-a" } }]);
    expect(screen.queryByRole("dialog")).toBeNull();
    await screen.findByRole("button", { name: "Transfer leadership off control-b" });
    const reads = server.inputs("replicas.health").length;
    await act(() => vi.advanceTimersByTimeAsync(settleAfter));
    expect(server.inputs("replicas.health")).toHaveLength(reads + 1);
  });

  test("needs another voter", async () => {
    const health = healthOf(["a", replicaOf("b", { membership: "non-voter" })]);
    const { user, server } = settings("replicas", "admin", health);
    const button = await screen.findByRole("button", {
      name: "Transfer leadership off control-a",
      description: "No other voter can take over.",
    });
    await user.click(button);
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(server.inputs("replicas.transfer")).toEqual([]);
  });

  test("that fails says why and stays", async () => {
    const { user, server } = settings("replicas", "admin");
    server.on("replicas.transfer", () => refuse(503, "RZ-CP-004", "no voter took over"));
    await user.click(
      await screen.findByRole("button", { name: "Transfer leadership off control-a" }),
    );
    const dialog = await dialogOf("Transfer leadership");
    await user.click(dialog.getByRole("button", { name: "Transfer leadership" }));
    expect(textOf(await dialog.findByRole("alert"))).toContain("No voter took over.");
  });
});

describe("removing a replica", () => {
  test("takes its typed server ID and a code", async () => {
    const page = settings("replicas", "admin");
    const { user, server } = page;
    server.on("replicas.delete", () => undefined);
    await user.click(await screen.findByRole("button", { name: "Remove control-c" }));
    const dialog = await dialogOf("Remove a replica");
    dialog.getByText("control-c.example:8092");
    await user.type(dialog.getByLabelText("Type control-c to confirm"), "control-b{Enter}");
    dialog.getByText("Type control-c exactly.");
    expect(server.inputs("replicas.delete")).toEqual([]);
    await user.clear(dialog.getByLabelText("Type control-c to confirm"));
    await user.type(dialog.getByLabelText("Type control-c to confirm"), "control-c{Enter}");
    await giveCode(page);
    await screen.findByText("Removed replica control-c.");
    expect(server.inputs("replicas.delete")).toMatchObject([{ path: { serverId: "control-c" } }]);
  });

  test("that is no voter yet says so", async () => {
    const health = healthOf(["a", "b", replicaOf("d", { membership: "non-voter" })]);
    const { user } = settings("replicas", "admin", health);
    await user.click(await screen.findByRole("button", { name: "Remove control-d" }));
    const dialog = await dialogOf("Remove a replica");
    expect(textOf(dialog.getByText(/leaves the Control Store/))).toMatch(
      /^The replica at control-d\.example:8092 leaves the Control Store/,
    );
  });

  test("is refused for the leader, with what to do first", async () => {
    settings("replicas", "admin");
    await screen.findByRole("button", {
      name: "Remove control-a",
      description: "It leads: transfer leadership to another voter first.",
    });
  });
});

describe("the Control Store", () => {
  const hold = { since: inMinutes(-5), reason: "restore" } as const;

  test.each([
    ["restore", "this deployment was restored from a backup"],
    ["rebuild", "this deployment started on an empty Control Store"],
  ] as const)("shows a viewer its version and the hold of a %s", async (reason, text) => {
    const health = healthOf(["a"], { hold: { ...hold, reason } });
    const { server } = settings("control-store", "viewer", health);
    await screen.findByText("Control Store version");
    expect(textOf(screen.getByRole("main"))).toMatch(
      new RegExp(
        `The restore hold is on since .* 5 min ago, as ${text}\\. Nothing new reaches a Node until an admin confirms it\\.Control Store version0\\.2$`,
      ),
    );
    expect(server.inputs("control-store.get")).toEqual([]);
  });

  test("shows an admin the version and what each replica reported", async () => {
    settings("control-store", "admin");
    expect(rowsOf(await screen.findByRole("table", { name: "Replica reports" }))).toEqual([
      ["control-a", "0.2.0", "90"],
      ["control-b", "Not reported", "None"],
    ]);
    expect(screen.queryByRole("heading", { name: "Restore" })).toBeNull();
    screen.getByRole("button", {
      name: "Finalize the upgrade",
      description: "No replica runs the next release.",
    });
  });

  test("shows an admin what each relay reported apart from the replicas", async () => {
    const { server } = settings("control-store", "admin");
    server.on("control-store.get", () => ({
      ...store,
      relays: [
        { serverId: "relay-eu", reported: true, binaryVersion: "0.2.0" },
        { serverId: "relay-us", reported: false },
      ],
    }));
    expect(rowsOf(await screen.findByRole("table", { name: "Regional relay reports" }))).toEqual([
      ["relay-eu", "0.2.0"],
      ["relay-us", "Not reported"],
    ]);
    expect(rowsOf(screen.getByRole("table", { name: "Replica reports" }))).toHaveLength(2);
  });

  test("names the conditions of a finalize that fail", async () => {
    const { server } = settings("control-store", "admin");
    server.on("control-store.get", () => ({
      ...store,
      target: "0.3",
      soakStart: inMinutes(-60),
      soakEnds: inMinutes(120),
      blockers: ["replica control-b reports 0.2.0, not 0.3", "the soak ends at 16:00"],
    }));
    await screen.findByText("These conditions of a finalize fail:");
    screen.getByText("Replica control-b reports 0.2.0, not 0.3.");
    screen.getByText("The soak ends at 16:00.");
    screen.getByText("Upgrade in progress");
    screen.getByRole("button", {
      name: "Finalize the upgrade",
      description: "A condition fails.",
    });
  });

  test("tells since when the conditions hold and when it finalizes on its own", async () => {
    const { server } = settings("control-store", "admin");
    server.on("control-store.get", () => ({
      ...store,
      target: "0.3",
      ready: true,
      heldSince: inMinutes(-60),
      finalizesAt: inMinutes(23 * 60),
    }));
    await screen.findByText("Ready to finalize");
    expect(factsOf()).toMatchObject({
      "Conditions hold since": "2026-12-22 13:00:00 1 h ago",
      "Finalizes on its own": "2026-12-23 13:00:00 in 23 h",
    });
  });

  test("is finalized with the typed version and a code", async () => {
    const page = settings("control-store", "admin");
    const { user, server } = page;
    const lastAdvance = { index: 120, from: "0.2", to: "0.3", at: inMinutes(0) };
    server
      .on("control-store.get", () => ({ ...store, target: "0.3", ready: true }))
      .on("control-store.finalize", () => {
        server.on("control-store.get", () => ({ ...store, version: "0.3", lastAdvance }));
        return { version: "0.3" };
      });
    await user.click(await screen.findByRole("button", { name: "Finalize the upgrade" }));
    const dialog = await dialogOf("Finalize the upgrade to 0.3");
    await user.type(dialog.getByLabelText("Type 0.3 to confirm"), "0.3{Enter}");
    await giveCode(page);
    await screen.findByText("The Control Store is at version 0.3.");
    const last = (await screen.findByText("Last advance")).nextElementSibling;
    expect(textOf(last)).toMatch(/^0\.2 to 0\.3 at index 120, .* just now$/);
  });

  test("is not finalized when the dialog is left", async () => {
    const { user, server } = settings("control-store", "admin");
    server.on("control-store.get", () => ({ ...store, target: "0.3", ready: true }));
    await user.click(await screen.findByRole("button", { name: "Finalize the upgrade" }));
    const dialog = await dialogOf("Finalize the upgrade to 0.3");
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(server.inputs("control-store.finalize")).toEqual([]);
  });

  test("tells whether the Node revocation list came with a restore", async () => {
    const { server } = settings("control-store", "admin");
    server.on("control-store.get", () => ({
      ...store,
      restore: {
        at: inMinutes(-30),
        backup: "shop.rzbackup",
        backupIndex: 77,
        storeEpoch: inMinutes(-30),
        retiredStoreEpoch: inMinutes(-90),
        revocationList: true,
      },
    }));
    await screen.findByText("Came with the restore");
    expect(screen.queryByRole("table", { name: "Retired deployments" })).toBeNull();
  });

  test("tells the restore it came from and the deployments it retires", async () => {
    const { server } = settings("control-store", "admin");
    const [storeEpoch, retiredStoreEpoch] = [inMinutes(-30), inMinutes(-90)];
    server.on("control-store.get", () => ({
      ...store,
      hold: { ...hold, clusters: [] },
      restore: {
        at: inMinutes(-30),
        backup: "shop.rzbackup",
        backupIndex: 77,
        storeEpoch,
        retiredStoreEpoch,
        revocationList: false,
      },
      retired: [{ storeEpoch: retiredStoreEpoch, serverCaFingerprint: digest }],
    }));
    await screen.findByRole("heading", { name: "Restore" });
    screen.getByText(/^The restore hold is on since/);
    screen.getByText("None, so Nodes enrolled before the restore enroll again");
    const [[, fingerprint] = []] = rowsOf(
      screen.getByRole("table", { name: "Retired deployments" }),
    );
    expect(fingerprint).toBe(`${digestText(digest)}Copy`);
  });
});

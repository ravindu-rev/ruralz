// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { screen, within } from "@testing-library/react";
import { describe, expect, test } from "vitest";
import type { ControlStore, RestoreHoldState } from "../../api/schema.gen";
import { inMinutes } from "../../test/browser";
import { global, healthOf } from "../../test/data";
import { digestOf } from "../../test/fleet";
import { dialogOf, giveCode, openConsole, rowsOf, tableOf, textOf } from "../../test/render";
import { FakeServer, refuse } from "../../test/server";
import { troublesOf } from "./Hold";

type Adoption = RestoreHoldState["clusters"][number];

/** Returns a Cluster whose Nodes run one Revision, which Ruralz Control holds. */
function adoptionOf(cluster: string, change: Partial<Adoption> = {}): Adoption {
  return {
    cluster,
    environment: "prod",
    adopted: digestOf("a"),
    reported: [{ digest: digestOf("a"), nodes: 12, recorded: true }],
    idle: 0,
    ...change,
  };
}

/** What a Cluster's Nodes run when a Node lags behind and Ruralz Control holds neither Revision. */
const divided: Partial<Adoption> = {
  reported: [
    { digest: digestOf("a"), nodes: 11, recorded: false },
    { digest: digestOf("b"), nodes: 1, recorded: true },
  ],
  idle: 2,
};

function held(
  clusters: readonly Adoption[],
  role: "admin" | "viewer" = "admin",
  reason: RestoreHoldState["reason"] = "restore",
) {
  const hold = { since: inMinutes(-5), reason };
  let store: ControlStore = {
    version: "0.2",
    replicas: [],
    ready: false,
    blockers: [],
    hold: { ...hold, clusters },
  };
  const server = new FakeServer()
    .signIn("ann", [global(role)])
    .on("replicas.health", () => healthOf(["a"], { hold }))
    .on("control-store.get", () => store);
  return {
    ...openConsole("/settings/control-store", server),
    /** Ends the hold, as another admin may. */
    end: () => {
      store = { version: "0.2", replicas: [], ready: false, blockers: [] };
    },
  };
}

test.each<[string, Adoption, readonly string[]]>([
  ["run one Revision that is held", adoptionOf("eu"), []],
  [
    "run none",
    { cluster: "eu", environment: "prod", reported: [], idle: 3 },
    [
      "None of its connected Nodes runs a Revision, so it continues with the one it completed last, if any.",
    ],
  ],
  [
    "run several, and most one that is not held",
    adoptionOf("eu", divided),
    [
      "Its Nodes run 2 Revisions, and those on another one receive rev-aaaaaaaaaaaa.",
      "Ruralz Control does not hold rev-aaaaaaaaaaaa, so it can deliver it to no other Node.",
    ],
  ],
  [
    "run one that is not held",
    adoptionOf("eu", { reported: [{ digest: digestOf("a"), nodes: 3, recorded: false }] }),
    ["Ruralz Control does not hold rev-aaaaaaaaaaaa, so it can deliver it to no other Node."],
  ],
])("a Cluster whose Nodes %s", (_, adoption, want) => {
  expect(troublesOf(adoption)).toEqual(want);
});

describe("the restore hold", () => {
  test("shows an admin what each Cluster continues with", async () => {
    held([adoptionOf("eu"), adoptionOf("us", divided), { cluster: "lab", reported: [], idle: 1 }]);
    expect(rowsOf(await tableOf("What each Cluster continues with"))).toEqual([
      ["eu", "rev-aaaaaaaaaaaaCopy on 12 Nodes", "", "0"],
      [
        "us",
        "rev-aaaaaaaaaaaaCopy on 11 NodesLook first Its Nodes run 2 Revisions, and those on another one receive rev-aaaaaaaaaaaa.Look first Ruralz Control does not hold rev-aaaaaaaaaaaa, so it can deliver it to no other Node.",
        "rev-bbbbbbbbbbbbCopy on 1 Node",
        "2",
      ],
      [
        "lab Not defined",
        "Look first None of its connected Nodes runs a Revision, so it continues with the one it completed last, if any.",
        "",
        "1",
      ],
    ]);
    const table = within(await tableOf("What each Cluster continues with"));
    expect(table.getAllByRole("link").map((link) => link.getAttribute("href"))).toEqual([
      "/console/clusters/eu",
      `/console/revisions/${encodeURIComponent(digestOf("a"))}?environment=prod`,
      "/console/clusters/us",
      `/console/revisions/${encodeURIComponent(digestOf("b"))}?environment=prod`,
    ]);
  });

  test("shows a viewer that it is on and nothing to confirm", async () => {
    const { server } = held([adoptionOf("eu")], "viewer");
    await screen.findByText(/^The restore hold is on since/);
    expect(screen.queryByRole("button", { name: "Confirm the restore hold" })).toBeNull();
    expect(server.inputs("control-store.get")).toEqual([]);
  });

  test("is confirmed with a code, after a look at what is not settled", async () => {
    const page = held([adoptionOf("eu"), adoptionOf("us", divided)]);
    const { user, server, end } = page;
    server.on("control-store.confirm", () => {
      end();
      return { confirmed: true };
    });
    await user.click(await screen.findByRole("button", { name: "Confirm the restore hold" }));
    const dialog = await dialogOf("Confirm the restore hold");
    dialog.getByText("1 Cluster to look at first:");
    expect(dialog.getAllByRole("listitem").map(textOf)).toEqual([
      "us: Its Nodes run 2 Revisions, and those on another one receive rev-aaaaaaaaaaaa. Ruralz Control does not hold rev-aaaaaaaaaaaa, so it can deliver it to no other Node.",
    ]);
    await user.click(dialog.getByRole("button", { name: "Confirm the hold" }));
    await giveCode(page);
    await screen.findByText("The restore hold is confirmed, and deliveries resume.");
    expect(server.inputs("control-store.confirm")).toHaveLength(1);
    expect(screen.queryByRole("heading", { name: "Restore hold" })).toBeNull();
  });

  test("stays on when the dialog is left", async () => {
    const { user, server } = held([adoptionOf("eu")]);
    await user.click(await screen.findByRole("button", { name: "Confirm the restore hold" }));
    const dialog = await dialogOf("Confirm the restore hold");
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(server.inputs("control-store.confirm")).toEqual([]);
    screen.getByRole("heading", { name: "Restore hold" });
  });

  test("says when every Cluster is settled", async () => {
    const { user } = held([adoptionOf("eu")]);
    await user.click(await screen.findByRole("button", { name: "Confirm the restore hold" }));
    const dialog = await dialogOf("Confirm the restore hold");
    dialog.getByText(
      "The connected Nodes of each Cluster run one Revision, which Ruralz Control holds.",
    );
    expect(dialog.queryByRole("listitem")).toBeNull();
  });

  test("that another admin confirmed before says so", async () => {
    const page = held([adoptionOf("eu")]);
    const { user, server, end } = page;
    server.on("control-store.confirm", () => {
      end();
      return { confirmed: false };
    });
    await user.click(await screen.findByRole("button", { name: "Confirm the restore hold" }));
    await user.click(
      (await dialogOf("Confirm the restore hold")).getByRole("button", {
        name: "Confirm the hold",
      }),
    );
    await giveCode(page);
    await screen.findByText("The restore hold was confirmed before.");
  });

  test("stays when its confirmation fails, and says why", async () => {
    const page = held([]);
    const { user, server } = page;
    server.on("control-store.confirm", () => refuse(503, "RZ-CP-004", "no leader"));
    await screen.findByText("No Cluster is defined, and no Node is connected.");
    await user.click(screen.getByRole("button", { name: "Confirm the restore hold" }));
    const dialog = await dialogOf("Confirm the restore hold");
    await user.click(dialog.getByRole("button", { name: "Confirm the hold" }));
    await giveCode(page);
    expect(textOf(await dialog.findByRole("alert"))).toContain("No leader.");
    screen.getByRole("heading", { name: "Restore hold" });
  });

  test.each([
    ["restore", /^Add again what was revoked since the backup: /],
    ["rebuild", /^Add again everything that was revoked before the rebuild: /],
  ] as const)("after a %s leads to what an operator settles first", async (reason, revoked) => {
    held([adoptionOf("eu")], "admin", reason);
    await screen.findByText("Before you confirm it:");
    screen.getByText(revoked);
    const main = within(screen.getByRole("main"));
    for (const [name, path] of [
      ["Nodes", "/console/nodes"],
      ["Rollouts", "/console/rollouts"],
      ["Revocations", "/console/revocations"],
    ] as const) {
      expect(main.getByRole("link", { name }).getAttribute("href")).toBe(path);
    }
  });
});

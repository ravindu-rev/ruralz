// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen, within } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import type { Answer, Input } from "../../api/client";
import type { Grant, Revocation, RevocationItem, RevocationState } from "../../api/schema.gen";
import { liveEvery } from "../../app/resource";
import { inMinutes } from "../../test/browser";
import { global, healthOf } from "../../test/data";
import { clusterOf, digestOf, fleetServer, inCluster, omit } from "../../test/fleet";
import { dialogOf, giveCode, openConsole, rowsOf, tableOf, type Rendered } from "../../test/render";
import { refuse } from "../../test/server";

const lists = "Revocation lists by Cluster";
const caption = "Entries by Cluster, newest first";
const idp = "https://idp.shop.example";

function stateOf(cluster: string, change: Partial<RevocationState> = {}): RevocationState {
  return {
    cluster,
    sequence: 1_797_900_000_012,
    markIssuedAt: inMinutes(-0.1),
    markAgeSeconds: 6.4,
    entries: 0,
    byType: {},
    cap: 100_000,
    reservedKeys: 1_000,
    keysServed: [],
    ...change,
  };
}

function entryOf(
  item: RevocationItem,
  sequence: number,
  change: Partial<Revocation> = {},
): Revocation {
  const cluster = change.cluster ?? "prod-eu";
  return {
    id: `${cluster}.${sequence}`,
    cluster,
    sequence,
    item,
    reason: "Leaked in a log",
    createdAt: inMinutes(-5),
    createdBy: { kind: "user", name: "ana" },
    ...change,
  };
}

const key = entryOf({ type: "key", issuer: idp, kid: "2026-09" }, 12);

type List = Answer<"revocations.list">;

/** Opens the Revocations with what the lists hold; dan is a security-admin. */
function open(
  path: string,
  answer: Partial<List> | ((query: Input<"revocations.list">["query"]) => Partial<List>),
  ...grants: Grant[]
): Rendered {
  const server = fleetServer(...(grants.length === 0 ? [global("security-admin")] : grants))
    .on("clusters.list", () => ({ clusters: [clusterOf("prod-eu"), clusterOf("prod-us")] }))
    .on("revocations.list", ({ query }) => ({
      clusters: [stateOf("prod-eu"), stateOf("prod-us")],
      entries: [],
      ...(typeof answer === "function" ? answer(query) : answer),
    }));
  return openConsole(path, server);
}

describe("the lists", () => {
  test("tell their sequence, their newest mark, their size and what is on them", async () => {
    open("/revocations", {
      clusters: [
        stateOf("prod-eu", {
          entries: 14,
          byType: { jwt: 12, key: 1, "api-key": 1 },
          keysServed: [{ entryId: key.id, issuer: idp, kid: "2026-09", nodes: 1 }],
        }),
        stateOf("prod-us", { markIssuedAt: inMinutes(-2), markAgeSeconds: 120 }),
      ],
    });
    expect(rowsOf(await tableOf(lists))).toEqual([
      [
        "prod-eu",
        "1,797,900,000,012",
        "6 s old Signed 2026-12-22 13:59:54",
        "14 (0.01%) of 100,000 1,000 are kept for IdP keys.",
        "12 tokens1 IdP key1 API key",
        "Served 2026-09 by https://idp.shop.example, as 1 connected Node sees",
      ],
      [
        "prod-us",
        "1,797,900,000,012",
        "2 min old Over 30 sSigned 2026-12-22 13:58:00Nodes cannot tell whether they lack an entry, and report revocation_sequence_gap.",
        "0 (0.00%) of 100,000 1,000 are kept for IdP keys.",
        "None",
        "None",
      ],
    ]);
    expect(screen.getByRole("link", { name: "12 tokens" }).getAttribute("href")).toBe(
      "/console/revocations?cluster=prod-eu&type=jwt",
    );
  });

  test("say when they are full, and what is still taken", async () => {
    open("/revocations", {
      clusters: [stateOf("prod-eu", { entries: 99_500, byType: { jwt: 99_500 } })],
    });
    const [row = []] = rowsOf(await tableOf(lists));
    expect(row[3]).toBe(
      "99,500 (99.50%) of 100,000 Full but for IdP keys1,000 are kept for IdP keys.A cut-off of a subject still takes the place of the entries for its tokens.",
    );
  });

  test("are missing while no online key can sign them", async () => {
    open("/revocations", { clusters: [] });
    await screen.findByText(/^No Cluster that your roles cover has a list yet/);
  });

  test("and the entries come from the leader alone, which is told once", async () => {
    const server = fleetServer(global("security-admin")).on("revocations.list", () =>
      refuse(503, "RZ-CP-004", "no replica leads"),
    );
    openConsole("/revocations", server);
    await screen.findByText(/^No replica leads/);
    expect(screen.queryByRole("heading", { name: "Entries" })).toBeNull();
  });

  test("and the entries stay once no replica leads, which is told in full once", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = open("/revocations", { entries: [key] });
    await tableOf(caption);
    server.on("revocations.list", () => refuse(503, "RZ-CP-004", "no replica leads"));
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    screen.getByText(/^No replica leads.* What follows is from /);
    screen.getByText(/^From .*, as no replica leads now\.$/);
    await tableOf(lists);
    await tableOf(caption);
  });

  test("tell that the restore hold keeps their entries back", async () => {
    const { server } = open("/revocations", {});
    server.on("replicas.health", () =>
      healthOf(["a"], { hold: { since: inMinutes(-9), reason: "restore" } }),
    );
    await screen.findByText(/^The restore hold is on, so no entry reaches a Node/);
  });
});

describe("the entries", () => {
  test("name each credential, why and by whom it was revoked, and when that ends", async () => {
    open("/revocations", {
      clusters: [
        stateOf("prod-eu", {
          entries: 6,
          byType: { key: 1 },
          keysServed: [{ entryId: key.id, issuer: idp, kid: "2026-09", nodes: 3 }],
        }),
      ],
      entries: [
        key,
        entryOf(
          { type: "jwt", issuer: idp, jti: "8f14\u200b", subject: "u-1842", exp: inMinutes(60) },
          11,
          { expiresAt: inMinutes(61), createdBy: { kind: "token", name: "ci" } },
        ),
        entryOf({ type: "subject", issuer: idp, subject: "u-7", cutOff: inMinutes(-5) }, 10, {
          expiresAt: inMinutes(24 * 60 - 4),
        }),
        entryOf({ type: "api-key", hash: digestOf("9") }, 9),
        entryOf({ type: "basic", username: "partner-a" }, 8),
        entryOf(
          { type: "certificate", issuer: "CN=Node CA", serial: "1a2b", notAfter: inMinutes(60) },
          7,
          {
            expiresAt: inMinutes(61),
            reason: "Node 01J9ZK3M7Q8R2T4V6X8Y0A1N01 is revoked",
            createdBy: { kind: "system", name: "control-a" },
          },
        ),
      ],
    });
    const added = "2026-12-22 13:55:00 5 min ago";
    expect(rowsOf(await tableOf(caption))).toEqual([
      [
        "IdP key 2026-09Of https://idp.shop.example Still served to 3 Nodes",
        "prod-euSequence 12",
        "Leaked in a log",
        `${added}By ana`,
        "Once you remove it, or no Node saw the key for 30 hours",
        "Remove",
      ],
      [
        "Token 8f14\\u200bOf https://idp.shop.example, subject u-1842",
        "prod-euSequence 11",
        "Leaked in a log",
        `${added}By API token ci`,
        "2026-12-22 15:01:00 in 1 h",
        "",
      ],
      [
        "Subject u-7Of https://idp.shop.example, tokens issued before 2026-12-22 13:55:00",
        "prod-euSequence 10",
        "Leaked in a log",
        `${added}By ana`,
        "2026-12-23 13:56:00 in 23 h",
        "",
      ],
      [
        "API key sha256:999999999999…Copy",
        "prod-euSequence 9",
        "Leaked in a log",
        `${added}By ana`,
        "Once no Revision that can reach a Node holds it",
        "",
      ],
      [
        "Basic user partner-a",
        "prod-euSequence 8",
        "Leaked in a log",
        `${added}By ana`,
        "Once no Revision that can reach a Node holds it",
        "",
      ],
      [
        "Client certificate 1a2bOf CN=Node CA",
        "prod-euSequence 7",
        "Node 01J9ZK3M7Q8R2T4V6X8Y0A1N01 is revoked",
        `${added}By Ruralz Control, for a revoked Node`,
        "2026-12-22 15:01:00 in 1 h",
        "",
      ],
    ]);
  });

  test("are filtered by Cluster and type, in the address, and come page by page", async () => {
    const { user, server } = open("/revocations?cluster=prod-eu", (query) =>
      query?.type === "basic"
        ? {}
        : query?.cursor === undefined
          ? { entries: [key], next: key.id }
          : { entries: [entryOf({ type: "basic", username: "partner-a" }, 8)] },
    );
    await user.click(await screen.findByRole("button", { name: "Show more" }));
    await screen.findByText("partner-a");
    await user.selectOptions(screen.getByLabelText("Type"), "Basic user");
    await screen.findByText("No entry is of this type.");
    expect(window.location.search).toBe("?cluster=prod-eu&type=basic");
    const asked = server.inputs("revocations.list").map(({ query }) => query);
    // The state of the lists is asked for by Cluster alone.
    expect(asked.filter(({ limit }) => limit === "1")).toEqual([
      { cluster: "prod-eu", limit: "1" },
    ]);
    expect(asked.filter(({ limit }) => limit === undefined)).toEqual([
      { cluster: "prod-eu" },
      { cluster: "prod-eu", cursor: key.id },
      { cluster: "prod-eu", type: "basic" },
    ]);
  });

  test("are those of the Cluster that is chosen", async () => {
    const { user } = open("/revocations", (query) =>
      query?.cluster === "prod-us" ? {} : { entries: [key] },
    );
    await screen.findByText("2026-09");
    await screen.findByRole("option", { name: "prod-us" });
    await user.selectOptions(screen.getByLabelText("Cluster"), "prod-us");
    await screen.findByText("No credential is revoked.");
    expect(window.location.search).toBe("?cluster=prod-us");
  });

  test("have no Cluster to choose where there is none", async () => {
    const { server } = open("/revocations", { clusters: [] });
    server.on("clusters.list", () => ({ clusters: [] }));
    await screen.findByText("No credential is revoked.");
    await vi.waitFor(() => {
      expect(screen.queryByLabelText("Cluster")).toBeNull();
    });
  });

  test("say when there is none", async () => {
    open("/revocations", {});
    await screen.findByText("No credential is revoked.");
  });

  test("say why they cannot be read", async () => {
    const { server } = open("/revocations", {});
    server.on("revocations.list", () =>
      refuse(503, "RZ-CP-020", "this replica has not read the revocation entries yet"),
    );
    await screen.findByText(/^Reading the revocation lists failed/);
  });
});

describe("revoking a credential", () => {
  test("takes the credential, the Cluster and why, and a code", async () => {
    const rendered = open("/revocations?cluster=prod-eu", { entries: [key] });
    const { user, server } = rendered;
    server.on("revocations.create", ({ body: { cluster, item, reason } }) =>
      entryOf(item, 13, { cluster, reason, createdBy: { kind: "user", name: "dan" } }),
    );
    await tableOf(caption);
    await user.click(screen.getByRole("button", { name: "Revoke a credential" }));
    const dialog = await dialogOf("Revoke a credential");
    await dialog.findByText("Nodes refuse this one token, until 60 s after it expires.");
    // The issuers of the entries are suggested, so that a new one matches letter for letter.
    expect(dialog.getByLabelText<HTMLInputElement>("Issuer").list?.options[0]?.value).toBe(idp);
    await user.type(dialog.getByLabelText("Issuer"), idp);
    await user.type(dialog.getByLabelText("Token ID"), "8f14e45f");
    await user.type(dialog.getByLabelText("Expires, optional"), "1797951600");
    dialog.getByText("2026-12-22 15:00:00");
    await user.type(dialog.getByLabelText("Reason"), "Leaked in a ticket");
    await user.click(dialog.getByRole("button", { name: "Revoke" }));
    await screen.findByText("Revoke token 8f14e45f in Cluster prod-eu", { exact: false });
    await giveCode(rendered);
    await screen.findByText("Cluster prod-eu refuses token 8f14e45f.");
    expect(server.inputs("revocations.create").at(-1)?.body).toEqual({
      cluster: "prod-eu",
      item: { type: "jwt", issuer: idp, jti: "8f14e45f", exp: "2026-12-22T15:00:00.000Z" },
      reason: "Leaked in a ticket",
    });
  });

  test("asks for what each type needs, and sends nothing that is refused", async () => {
    const { user, server } = open("/revocations", {});
    await user.click(await screen.findByRole("button", { name: "Revoke a credential" }));
    const dialog = await dialogOf("Revoke a credential");
    await user.selectOptions(await dialog.findByLabelText("Type"), "Client certificate");
    expect(dialog.getAllByRole("textbox").map((field) => (field as HTMLInputElement).name)).toEqual(
      ["issuer", "serial", "notAfter", "reason"],
    );
    await user.selectOptions(dialog.getByLabelText("Type"), "API key");
    await user.type(dialog.getByLabelText("Hash"), "rz_live_1");
    await user.click(dialog.getByRole("button", { name: "Revoke" }));
    dialog.getByText("Choose a Cluster.");
    dialog.getByText("This is not sha256: and 64 hexadecimal digits.");
    dialog.getByText("This is needed.");
    expect(document.activeElement).toBe(dialog.getByLabelText("Cluster"));
    expect(server.inputs("revocations.create")).toEqual([]);
  });

  test("offers the Clusters whose list the user's roles let them change", async () => {
    const { user } = open(
      "/revocations",
      {},
      inCluster("security-admin", "prod-us"),
      global("viewer"),
    );
    await user.click(await screen.findByRole("button", { name: "Revoke a credential" }));
    const dialog = await dialogOf("Revoke a credential");
    const options = within(await dialog.findByLabelText("Cluster")).getAllByRole("option");
    expect(options.map(({ textContent }) => textContent)).toEqual(["Choose a Cluster", "prod-us"]);
  });

  test("says that an entry refuses the credential for as long already", async () => {
    const rendered = open("/revocations?cluster=prod-eu", {});
    const { user, server } = rendered;
    server.on("revocations.create", () => entryOf({ type: "basic", username: "partner-a" }, 8));
    await user.click(await screen.findByRole("button", { name: "Revoke a credential" }));
    const dialog = await dialogOf("Revoke a credential");
    await user.selectOptions(await dialog.findByLabelText("Type"), "Basic user");
    await user.type(dialog.getByLabelText("Username"), "partner-a");
    await user.type(dialog.getByLabelText("Reason"), "Left");
    await user.click(dialog.getByRole("button", { name: "Revoke" }));
    await giveCode(rendered);
    await screen.findByText(
      "Cluster prod-eu refuses basic user partner-a for as long already, by an entry of ana.",
    );
  });

  test.each([
    [
      "a full list",
      refuse(409, "RZ-CP-022", "the list is at its cap: Cluster prod-eu takes 100000 entries"),
      /The list is at its cap/,
      false,
    ],
    [
      "a missing online key",
      refuse(503, "RZ-CP-014", "no accepted anchor set lists the online key"),
      /No accepted anchor set lists the online key/,
      true,
    ],
  ])("keeps what was typed when it fails by %s", async (_, refused, text, keys) => {
    const rendered = open("/revocations?cluster=prod-eu", { entries: [key] });
    const { user, server } = rendered;
    server.on("revocations.create", () => refused);
    await user.click(
      await screen.findByRole("button", {
        name: "Revoke elsewhere: IdP key 2026-09",
      }),
    );
    const dialog = await dialogOf("Revoke a credential");
    await user.selectOptions(await dialog.findByLabelText("Cluster"), "prod-us");
    await user.click(dialog.getByRole("button", { name: "Revoke" }));
    await giveCode(rendered);
    await dialog.findByText(text);
    expect(dialog.getByLabelText<HTMLInputElement>("Key ID").value).toBe("2026-09");
    expect(dialog.queryByRole("link", { name: "Keys in Settings" }) !== null).toBe(keys);
  });

  test("goes on in another Cluster with what an entry names", async () => {
    const rendered = open("/revocations?cluster=prod-eu", { entries: [key] });
    const { user, server } = rendered;
    server.on("revocations.create", ({ body: { cluster, item, reason } }) =>
      entryOf(item, 5, { cluster, reason, createdBy: { kind: "user", name: "dan" } }),
    );
    await user.click(
      await screen.findByRole("button", {
        name: "Revoke elsewhere: IdP key 2026-09",
      }),
    );
    const dialog = await dialogOf("Revoke a credential");
    const cluster = await dialog.findByLabelText("Cluster");
    expect(within(cluster).queryByRole("option", { name: "prod-eu" })).toBeNull();
    await user.selectOptions(cluster, "prod-us");
    await user.click(dialog.getByRole("button", { name: "Revoke" }));
    await giveCode(rendered);
    await screen.findByText("Cluster prod-us refuses IdP key 2026-09.");
    expect(server.inputs("revocations.create").at(-1)?.body).toEqual({
      cluster: "prod-us",
      item: key.item,
      reason: "Leaked in a log",
    });
  });

  test.each<[RevocationItem, string]>([
    [{ type: "jwt", issuer: idp, jti: "8f14", exp: inMinutes(60) }, "token 8f14"],
    [
      { type: "subject", issuer: idp, subject: "u-7\u202e", cutOff: inMinutes(-5) },
      "subject u-7\\u202e",
    ],
    [{ type: "api-key", hash: digestOf("9") }, `API key ${digestOf("9")}`],
    [{ type: "basic", username: "partner-a" }, "basic user partner-a"],
    [
      { type: "certificate", issuer: "CN=Node CA", serial: "1a2b", notAfter: inMinutes(60) },
      "client certificate 1a2b",
    ],
  ])("is offered for each credential by its name: %o", async (item, name) => {
    open("/revocations", { entries: [entryOf(item, 9)] });
    await screen.findByRole("button", { name: `Revoke elsewhere: ${name}` });
    // An entry of any other type than an IdP key ends by itself.
    expect(screen.queryByRole("button", { name: /^Remove/ })).toBeNull();
  });

  test("is not offered for another Cluster where there is none", async () => {
    open("/revocations", { clusters: [stateOf("prod-eu")], entries: [key] });
    await screen.findByRole("button", { name: "Remove IdP key 2026-09 of Cluster prod-eu" });
    expect(screen.queryByRole("button", { name: /another Cluster/ })).toBeNull();
  });
});

describe("removing the entry of an IdP key", () => {
  test("takes a code, and says what is accepted again", async () => {
    let entries = [key];
    const rendered = open("/revocations", () => ({ clusters: [stateOf("prod-eu")], entries }));
    const { user, server } = rendered;
    server.on("revocations.delete", () => {
      entries = [];
      return undefined;
    });
    await user.click(
      await screen.findByRole("button", { name: "Remove IdP key 2026-09 of Cluster prod-eu" }),
    );
    const dialog = await dialogOf("Remove IdP key 2026-09 from the list of Cluster prod-eu");
    dialog.getByText(/^The Nodes take the key from its issuer again/);
    expect(dialog.queryByText(/^Its issuer still serves the key/)).toBeNull();
    await user.click(dialog.getByRole("button", { name: "Remove" }));
    await giveCode(rendered);
    await screen.findByText("The Nodes of Cluster prod-eu no longer refuse IdP key 2026-09.");
    await screen.findByText("No credential is revoked.");
    expect(server.inputs("revocations.delete").at(-1)?.path).toEqual({ entryId: "prod-eu.12" });
  });

  test("warns while the issuer still serves the key", async () => {
    const { user } = open("/revocations", {
      clusters: [
        stateOf("prod-eu", {
          keysServed: [{ entryId: key.id, issuer: idp, kid: "2026-09", nodes: 3 }],
        }),
      ],
      entries: [key],
    });
    await user.click(
      await screen.findByRole("button", { name: "Remove IdP key 2026-09 of Cluster prod-eu" }),
    );
    const dialog = await dialogOf("Remove IdP key 2026-09 from the list of Cluster prod-eu");
    dialog.getByText(/^Its issuer still serves the key to 3 connected Nodes/);
  });

  test("says why it is refused", async () => {
    const rendered = open("/revocations", { entries: [key] });
    const { user, server } = rendered;
    server.on("revocations.delete", () => refuse(404, "RZ-CP-025", "revocation entry prod-eu.12"));
    await user.click(
      await screen.findByRole("button", { name: "Remove IdP key 2026-09 of Cluster prod-eu" }),
    );
    const dialog = await dialogOf("Remove IdP key 2026-09 from the list of Cluster prod-eu");
    await user.click(dialog.getByRole("button", { name: "Remove" }));
    await giveCode(rendered);
    await dialog.findByText(/Revocation entry prod-eu.12/);
  });
});

test("a subject without a cut-off is shown without one", async () => {
  const item = { type: "subject", issuer: idp, subject: "u-7", cutOff: inMinutes(-5) } as const;
  open("/revocations", { entries: [entryOf(omit(item, "cutOff"), 10)] });
  const [[credential] = []] = rowsOf(await tableOf(caption));
  expect(credential).toBe("Subject u-7Of https://idp.shop.example");
});

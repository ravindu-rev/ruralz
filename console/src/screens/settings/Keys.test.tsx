// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { fireEvent, screen, within } from "@testing-library/react";
import { beforeEach, describe, expect, test, vi } from "vitest";
import type { Role, Trust } from "../../api/schema.gen";
import { inMinutes } from "../../test/browser";
import { global, healthOf } from "../../test/data";
import { digestOf, omit } from "../../test/fleet";
import {
  dialogOf,
  factsOf,
  giveCode,
  openConsole,
  rowsOf,
  tableOf,
  textOf,
} from "../../test/render";
import { FakeServer, answer, refuse } from "../../test/server";
import { anchorSetOf, heldKey, keyOf, rootId, serverCa, signedOf, trustOf } from "../../test/trust";
import { save } from "../../ui/save";

vi.mock("../../ui/save", () => ({ save: vi.fn() }));

/** The files that the browser saved, in order, each with its JSON value. */
async function savedFiles(): Promise<{ name: string; value: unknown }[]> {
  return Promise.all(
    vi.mocked(save).mock.calls.map(async ([content, name]) => ({
      name,
      value: JSON.parse(await content.text()) as unknown,
    })),
  );
}

beforeEach(() => {
  vi.mocked(save).mockClear();
});

function keys(trust: Trust = trustOf(), role: Role = "admin", health = healthOf(["a"])) {
  let is = trust;
  const server = new FakeServer()
    .signIn("ann", [global(role)])
    .on("replicas.health", () => health)
    .on("trust.get", () => is);
  return {
    ...openConsole("/settings/keys", server),
    /** Answers another trust from now on. */
    now: (next: Trust) => {
      is = next;
    },
  };
}

/** Returns the queries within a section of the page, by its title. */
async function sectionOf(name: string) {
  const section = (await screen.findByRole("heading", { name })).closest("section");
  if (section === null) {
    throw new Error(`${name} heads no section`);
  }
  return Object.assign(within(section), { section });
}

/** Chooses the file of a Signed object in the dialog that is open. */
function choose(dialog: Awaited<ReturnType<typeof dialogOf>>, value: unknown): void {
  const text = typeof value === "string" ? value : JSON.stringify(value);
  const file = new File([text], "signed.json");
  fireEvent.change(dialog.getByLabelText("Signed file"), { target: { files: [file] } });
}

describe("the online keys", () => {
  test("are shown newest first with what each does and whether Nodes trust it", async () => {
    keys(
      trustOf({
        anchorSet: anchorSetOf("123"),
        pendingKeyId: digestOf("3"),
        onlineKeys: [
          heldKey("1", "retiring", -90),
          heldKey("2", "active", -60),
          heldKey("3", "pending", -30),
          { ...heldKey("4", "new", -5), external: true },
        ],
      }),
    );
    expect(rowsOf(await tableOf("Online keys, newest first"))).toEqual([
      [
        "sha256:444444444444…Copy",
        "New Waits for an anchor set that adds it.",
        "No",
        expect.stringMatching(/ 5 min ago$/),
        "The external signer",
      ],
      [
        "sha256:333333333333…Copy",
        "Pending Signs once every connected Node has the accepted anchor set.",
        "Yes",
        expect.stringMatching(/ 30 min ago$/),
        "The Control Store",
      ],
      [
        "sha256:222222222222…Copy",
        "Active Signs everything.",
        "Yes",
        expect.stringMatching(/ 1 h ago$/),
        "The Control Store",
      ],
      [
        "sha256:111111111111…Copy",
        "Retiring Signs nothing more, and goes once no Node and no signature names it.",
        "Yes",
        expect.stringMatching(/ 1 h ago$/),
        "The Control Store",
      ],
    ]);
    expect(screen.queryByText(/nothing can be signed/)).toBeNull();
  });

  test("of which none signs before the first anchor set", async () => {
    keys(
      omit(
        trustOf({
          onlineKeys: [heldKey("1", "new")],
          nextAnchorSet: { onlineKeys: [keyOf("1")], serverCaFingerprint: serverCa },
        }),
        "anchorSet",
        "signedAnchorSet",
        "storeEpoch",
        "activeKeyId",
      ),
    );
    await screen.findByText(
      /^No anchor set is accepted yet, so nothing can be signed and no Node receives a Revision\./,
    );
    const next = await sectionOf("Next anchor set");
    expect(next.getAllByRole("listitem").map(textOf)).toEqual([
      "Adds online key sha256:111111111111…Copy",
      "Opens a new store epoch, so everything is signed again",
    ]);
    expect(next.queryByRole("button", { name: "Remove a stolen key" })).toBeNull();
    (await sectionOf("Accepted anchor set")).getByText("None yet.");
  });

  test("of which none signs when the accepted set lists none that is held", async () => {
    keys(omit(trustOf({ anchorSet: anchorSetOf("5") }), "activeKeyId"));
    await screen.findByText(
      /^The accepted anchor set lists no online key that Ruralz Control holds, so nothing can be signed/,
    );
    const accepted = await sectionOf("Accepted anchor set");
    expect(factsOf(accepted.section)["Online keys"]).toBe(
      "sha256:555555555555…Copy Not held anymore",
    );
  });

  test("do not change during the restore hold", async () => {
    const hold = { since: inMinutes(-5), reason: "restore" } as const;
    const trust = trustOf({
      onlineKeys: [heldKey("1", "active", -60), heldKey("2", "pending", -30)],
    });
    keys(trust, "viewer", healthOf(["a"], { hold }));
    await screen.findByText(
      "The restore hold is on, so the pending key waits until an admin confirms it.",
    );
  });
});

describe("rotating the key", () => {
  test("creates the next one, which the next anchor set adds", async () => {
    const page = keys();
    const { user, server, now } = page;
    server.on("trust.rotate", () => {
      now(
        trustOf({
          onlineKeys: [heldKey("1", "active"), heldKey("2", "new", 0)],
          nextAnchorSet: {
            storeEpoch: anchorSetOf("1").storeEpoch,
            onlineKeys: [keyOf("1"), keyOf("2")],
            serverCaFingerprint: serverCa,
          },
        }),
      );
      return heldKey("2", "new", 0);
    });
    await user.click(await screen.findByRole("button", { name: "Rotate the key" }));
    const dialog = await dialogOf("Rotate the online key");
    expect(dialog.queryByText(/external signer/)).toBeNull();
    expect(dialog.queryByText(/waits for an anchor set already/)).toBeNull();
    await user.click(dialog.getByRole("button", { name: "Create the next key" }));
    await screen.findByText(
      "Online key sha256:222222222222… waits for an anchor set that adds it.",
    );
    expect(server.inputs("trust.rotate")).toHaveLength(1);
    const next = await sectionOf("Next anchor set");
    expect((await next.findAllByRole("listitem")).map(textOf)).toEqual([
      "Adds online key sha256:222222222222…Copy",
    ]);
  });

  test("tells of a key that waits already, and of an external signer that names it again", async () => {
    const waiting = { ...heldKey("2", "new", -5), external: true };
    const { user, server } = keys(
      trustOf({ onlineKeys: [{ ...heldKey("1", "active"), external: true }, waiting] }),
    );
    server.on("trust.rotate", () => waiting);
    await user.click(await screen.findByRole("button", { name: "Rotate the key" }));
    const dialog = await dialogOf("Rotate the online key");
    dialog.getByText(/^An external signer holds the keys: create the next one there/);
    dialog.getByText(/waits for an anchor set already\. Create another one only/);
    await user.click(dialog.getByRole("button", { name: "Create the next key" }));
    await screen.findByText(
      "The signer still names online key sha256:222222222222…, which waits for an anchor set already.",
    );
  });

  test("that is refused says why and stays", async () => {
    const { user, server } = keys();
    server.on("trust.rotate", () =>
      refuse(409, "RZ-CP-017", "8 online keys wait: upload an anchor set that lists the newest"),
    );
    await user.click(await screen.findByRole("button", { name: "Rotate the key" }));
    const dialog = await dialogOf("Rotate the online key");
    await user.click(dialog.getByRole("button", { name: "Create the next key" }));
    expect(textOf(await dialog.findByRole("alert"))).toContain("8 online keys wait");
  });

  test.each<[Role, string | undefined, string | undefined]>([
    [
      "viewer",
      "Needs the admin role, bound globally.",
      "Needs the security-admin role, bound globally.",
    ],
    ["admin", undefined, undefined],
  ])("and uploading are for their roles: %s", async (role, rotate, upload) => {
    keys(trustOf(), role);
    const reason = (description: string | undefined) =>
      description === undefined ? {} : { description };
    await screen.findByRole("button", { name: "Rotate the key", ...reason(rotate) });
    screen.getByRole("button", { name: "Upload an anchor set", ...reason(upload) });
    screen.getByRole("button", { name: "Remove a stolen key", ...reason(upload) });
    screen.getByRole("button", { name: "Upload a root link", ...reason(upload) });
  });
});

describe("the next anchor set", () => {
  test("is saved as ruralz trust sign takes it, with the command that signs it", async () => {
    const next = {
      storeEpoch: "2026-12-01T09:00:00.000000001Z",
      onlineKeys: [keyOf("1"), keyOf("2")],
      serverCaFingerprint: digestOf("7"),
      pluginTrustPolicy: { mode: "warn" },
    };
    const { user } = keys(trustOf({ nextAnchorSet: next }));
    const section = await sectionOf("Next anchor set");
    expect(section.getAllByRole("listitem").map(textOf)).toEqual([
      "Adds online key sha256:222222222222…Copy",
      "Names another server CA",
      "Brings another Plugin trust policy",
    ]);
    section.getByText(
      "ruralz trust sign anchor-set.json --root-key-file FILE --output-file anchor-set.signed.json",
    );
    await user.click(section.getByRole("button", { name: "Download it to sign" }));
    expect(await savedFiles()).toEqual([{ name: "anchor-set.json", value: next }]);
  });

  test("that changes nothing says so", async () => {
    keys();
    await screen.findByText(
      "The accepted anchor set holds all of this already, so nothing waits to be signed.",
    );
  });

  test("is missing while there is no key to list", async () => {
    keys(omit(trustOf({ onlineKeys: [] }), "nextAnchorSet"));
    await screen.findByText(
      "There is nothing to sign yet: Ruralz Control holds no online key or no server CA.",
    );
    screen.getByText("No online key is held.");
  });
});

describe("an anchor set that the trust root signed", () => {
  const next = anchorSetOf("12", { version: "2026-12-22T13:59:00Z" });
  const rotating = trustOf({
    onlineKeys: [heldKey("1", "active"), heldKey("2", "new", -5)],
  });

  test("is uploaded with a code, once the user saw what it changes", async () => {
    const page = keys(rotating);
    const { user, server, now } = page;
    server.on("trust.anchor-sets.create", () => {
      const accepted = trustOf({
        ...rotating,
        anchorSet: next,
        pendingKeyId: digestOf("2"),
        onlineKeys: [heldKey("1", "active"), heldKey("2", "pending", -5)],
      });
      now(accepted);
      return accepted;
    });
    await user.click(await screen.findByRole("button", { name: "Upload an anchor set" }));
    const dialog = await dialogOf("Upload an anchor set");
    await user.click(dialog.getByRole("button", { name: "Upload" }));
    dialog.getByText("Choose a file of ruralz trust sign.");
    choose(dialog, signedOf(next));
    await dialog.findByText("It changes");
    expect(factsOf(await screen.findByRole("dialog"))).toEqual({
      Signed: expect.stringMatching(/ 1 min ago$/) as string,
      "By trust root": "sha256:999999999999…Copy",
      "It changes": "Adds online key sha256:222222222222…Copy",
      "Signs then": "sha256:222222222222…Copy once every connected Node has the set",
    });
    await user.click(dialog.getByRole("button", { name: "Upload" }));
    await giveCode(page);
    await screen.findByText("The anchor set is accepted.");
    expect(server.inputs("trust.anchor-sets.create")).toMatchObject([{ body: signedOf(next) }]);
    await screen.findByText("Pending");
  });

  test("that removes a stolen key shows what it has every Node refuse", async () => {
    const { user } = keys(rotating);
    await user.click(await screen.findByRole("button", { name: "Upload an anchor set" }));
    const dialog = await dialogOf("Upload an anchor set");
    const version = "2026-12-22T13:59:00Z";
    const removal = anchorSetOf("2", {
      version,
      storeEpoch: version,
      serverCaFingerprint: digestOf("7"),
      compromisedSince: inMinutes(-600),
    });
    choose(dialog, signedOf(removal));
    await dialog.findByText("It changes");
    expect(dialog.getAllByRole("listitem").map(textOf)).toEqual([
      "Adds online key sha256:222222222222…Copy",
      "Drops online key sha256:111111111111…Copy",
      "Names another server CA",
      "Has Nodes refuse what a key outside it signed after 2026-12-22 04:00:00 10 h ago",
      "Opens a new store epoch, so everything is signed again",
    ]);
  });

  test("that changes nothing says so", async () => {
    const { user } = keys();
    await user.click(await screen.findByRole("button", { name: "Upload an anchor set" }));
    const dialog = await dialogOf("Upload an anchor set");
    choose(dialog, signedOf({ ...trustOf().anchorSet, version: "2026-12-22T13:59:00Z" }));
    await dialog.findByText("It changes");
    expect(factsOf(await screen.findByRole("dialog"))).toMatchObject({ "It changes": "Nothing" });
  });

  test("that Ruralz Control would refuse is told apart before", async () => {
    const { user } = keys(rotating);
    await user.click(await screen.findByRole("button", { name: "Upload an anchor set" }));
    const dialog = await dialogOf("Upload an anchor set");
    const old = anchorSetOf("5", {
      version: "2026-12-09T09:00:00Z",
      storeEpoch: "2026-11-01T09:00:00Z",
    });
    choose(dialog, signedOf(old, digestOf("6")));
    await dialog.findByText("Not newer than the accepted one");
    dialog.getByText("Not the newest root");
    dialog.getByText("Not the current one");
    dialog.getByText("No key that Ruralz Control holds");
  });

  test("that is refused says why, and another file takes its place", async () => {
    const page = keys(rotating);
    const { user, server } = page;
    server.on("trust.anchor-sets.create", () =>
      refuse(422, "RZ-CP-024", "anchor set: the signature does not verify"),
    );
    await user.click(await screen.findByRole("button", { name: "Upload an anchor set" }));
    const dialog = await dialogOf("Upload an anchor set");
    choose(dialog, signedOf(next));
    await dialog.findByText("It changes");
    await user.click(dialog.getByRole("button", { name: "Upload" }));
    await giveCode(page);
    expect(textOf(await dialog.findByRole("alert"))).toBe(
      "Anchor set: the signature does not verify. RZ-CP-024, request r-1",
    );
    choose(dialog, "no JSON");
    await dialog.findByText("This file holds no signed object, as ruralz trust sign writes it.");
    expect(dialog.queryByText("It changes")).toBeNull();
  });

  test("of more than Ruralz Control takes is not read", async () => {
    const { user } = keys();
    await user.click(await screen.findByRole("button", { name: "Upload an anchor set" }));
    const dialog = await dialogOf("Upload an anchor set");
    choose(dialog, " ".repeat((2 << 20) + 1));
    await dialog.findByText("A signed file holds at most 2.0 MiB, and this one slightly more.");
  });

  test("cannot be uploaded where no root is pinned", async () => {
    keys(omit(trustOf({ roots: [] }), "trustRootFingerprint"));
    await screen.findByRole("button", {
      name: "Upload an anchor set",
      description: /^No trust root is pinned/,
    });
    screen.getByRole("button", {
      name: "Upload a root link",
      description: /^No trust root is pinned/,
    });
    screen.getByText("None pinned");
  });
});

describe("a stolen key", () => {
  const trust = trustOf({
    anchorSet: anchorSetOf("1"),
    onlineKeys: [heldKey("1", "active"), heldKey("2", "new", -5)],
    nextAnchorSet: {
      storeEpoch: anchorSetOf("1").storeEpoch,
      onlineKeys: [keyOf("1"), keyOf("2")],
      serverCaFingerprint: serverCa,
    },
  });

  test("is left out of a set that opens a store epoch, and the set uploaded", async () => {
    const { user } = keys(trust);
    await user.click(await screen.findByRole("button", { name: "Remove a stolen key" }));
    const dialog = await dialogOf("Remove a stolen key");
    await user.click(dialog.getByRole("button", { name: "Download the set to sign" }));
    dialog.getByText("Choose the stolen key.");
    dialog.getByText("Enter since when the key may be stolen.");
    await user.click(dialog.getByLabelText(/^sha256:111111111111… active, created /));
    fireEvent.change(dialog.getByLabelText("Stolen since"), {
      target: { value: "2026-12-20T08:30" },
    });
    await user.click(dialog.getByRole("button", { name: "Download the set to sign" }));
    expect(await savedFiles()).toEqual([
      {
        name: "anchor-set.json",
        value: {
          onlineKeys: [keyOf("2")],
          serverCaFingerprint: serverCa,
          compromisedSince: new Date("2026-12-20T08:30").toISOString(),
        },
      },
    ]);
    const after = await dialogOf("Remove a stolen key");
    after.getByText(/^ruralz trust sign anchor-set\.json/);
    await user.click(after.getByRole("button", { name: "Upload the anchor set" }));
    await dialogOf("Upload an anchor set");
  });

  test.each([
    [
      "Ruralz Control no longer holds",
      "sha256:222222222222… not held anymore, and still trusted by Nodes",
    ],
    ["an earlier set dropped", "A key that an earlier anchor set dropped"],
  ])("that %s is refused from its theft on", async (_, label) => {
    const { user } = keys(trustOf({ anchorSet: anchorSetOf("21") }));
    await user.click(await screen.findByRole("button", { name: "Remove a stolen key" }));
    const dialog = await dialogOf("Remove a stolen key");
    await user.click(dialog.getByLabelText(label));
    fireEvent.change(dialog.getByLabelText("Stolen since"), {
      target: { value: "2026-12-20T08:30" },
    });
    await user.click(dialog.getByRole("button", { name: "Download the set to sign" }));
    expect((await savedFiles()).map(({ value }) => value)).toEqual([
      {
        onlineKeys: [keyOf("1")],
        serverCaFingerprint: serverCa,
        compromisedSince: new Date("2026-12-20T08:30").toISOString(),
      },
    ]);
  });

  test("cannot be every key, nor stolen in the time to come", async () => {
    const { user } = keys();
    await user.click(await screen.findByRole("button", { name: "Remove a stolen key" }));
    const dialog = await dialogOf("Remove a stolen key");
    await user.click(dialog.getByLabelText(/^sha256:111111111111…/));
    fireEvent.change(dialog.getByLabelText("Stolen since"), {
      target: { value: "2027-01-01T00:00" },
    });
    await user.click(dialog.getByRole("button", { name: "Download the set to sign" }));
    dialog.getByText("One key has to stay, to sign with. Rotate the key first.");
    dialog.getByText("This time is yet to come.");
    expect(await savedFiles()).toEqual([]);
  });
});

describe("the accepted anchor set", () => {
  test("shows what Nodes trust by it", async () => {
    const policy = {
      mode: "enforce",
      identities: [{ issuer: "https://token.actions.example", subject: "shop" }],
      keys: ["-----BEGIN PUBLIC KEY-----"],
    };
    const set = anchorSetOf("1", {
      pluginTrustPolicy: policy,
      compromisedSince: inMinutes(-600),
    });
    const { user } = keys(trustOf({ anchorSet: set, signedAnchorSet: signedOf(set) }));
    const { section, ...accepted } = await sectionOf("Accepted anchor set");
    expect(factsOf(section)).toMatchObject({
      "By trust root": "sha256:999999999999…Copy",
      "Store epoch": expect.stringMatching(/ 21 days ago$/) as string,
      "Online keys": "sha256:111111111111…Copy",
      "Server CA": "sha256:888888888888…Copy",
      "Compromised since": expect.stringMatching(
        / 10 h ago, for every key outside this set$/,
      ) as string,
    });
    await user.click(accepted.getByText(/1 identity and 1 key$/));
    accepted.getByText(/"issuer": "https:\/\/token\.actions\.example"/);
  });

  test("without a Plugin trust policy says that Nodes refuse every Plugin", async () => {
    const version = "2026-12-01T09:00:00.000000001Z";
    keys(trustOf({ anchorSet: anchorSetOf("1", { version }) }));
    const { section } = await sectionOf("Accepted anchor set");
    expect(factsOf(section)).toMatchObject({
      "Store epoch": "Opened by this set",
      "Plugin trust policy": "None, so Nodes refuse every Plugin",
    });
  });
});

describe("the trust root", () => {
  test("shows what a Node's first connection trusts", async () => {
    keys();
    const { section, ...root } = await sectionOf("Trust root");
    expect(factsOf(section)).toEqual({
      "Trust root": "sha256:999999999999…Copy",
      "Server CA": "sha256:888888888888…Copy",
    });
    expect(root.queryByRole("table")).toBeNull();
  });

  test("shows the roots before it", async () => {
    keys(
      trustOf({
        roots: [
          { keyId: digestOf("6"), publicKey: btoa("root 6") },
          { keyId: rootId, publicKey: btoa("root 9"), since: inMinutes(-60) },
        ],
      }),
    );
    expect(rowsOf(await tableOf("Trust roots, newest first"))).toEqual([
      ["sha256:999999999999…Copy", expect.stringMatching(/ 1 h ago$/)],
      ["sha256:666666666666…Copy", "The first ruralz control serve"],
    ]);
  });

  test("changes with a root link that the root before signed, and a code", async () => {
    const page = keys();
    const { user, server } = page;
    server.on("trust.root-links.create", () => answer(201, trustOf()));
    await user.click(await screen.findByRole("button", { name: "Upload a root link" }));
    const dialog = await dialogOf("Upload a root link");
    const link = { version: inMinutes(-1), previousKeyId: rootId, rootKey: btoa("root 7") };
    choose(dialog, signedOf(link));
    await dialog.findByText("Next trust root");
    expect(factsOf(await screen.findByRole("dialog"))).toMatchObject({
      "By trust root": "sha256:999999999999…Copy",
      "Next trust root": "sha256:41d86569bced…Copy",
    });
    await user.click(dialog.getByRole("button", { name: "Upload" }));
    await giveCode(page);
    await screen.findByText("The root link is accepted.");
    expect(server.inputs("trust.root-links.create")).toMatchObject([{ body: signedOf(link) }]);
  });
});

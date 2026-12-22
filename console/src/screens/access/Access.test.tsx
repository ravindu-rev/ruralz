// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { fireEvent, screen, within } from "@testing-library/react";
import { describe, expect, test } from "vitest";
import type { Access, Binding, Grant, Role, SigningKey, Token } from "../../api/schema.gen";
import { inMinutes } from "../../test/browser";
import { global } from "../../test/data";
import { dialogOf, giveCode, openConsole, rowsOf, textOf } from "../../test/render";
import { FakeServer, refuse } from "../../test/server";
import { rowsAtOnce } from "../../ui/Table";

const day = 24 * 60;
const inProd = { kind: "environment", name: "prod" } as const;

function bind(id: string, user: string, role: Role, scope: Grant["scope"]): Binding {
  return { id, user, role, scope };
}

const token: Token = {
  id: "01JZXV5E2W8Q4N7M3K6T9R0PAB",
  user: "bo",
  grants: [{ role: "operator", scope: inProd }],
  created: inMinutes(-day),
  expires: inMinutes(30 * day),
};

const signingKey: SigningKey = {
  id: "0123456789abcdef0123456789abcdef",
  user: "bo",
  kind: "ssh",
  fingerprint: "SHA256:uNiVztksCsDhcc0u9e8BrsXnrRfqLeLJOfGcRQzgKVg",
  publicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGJv",
  created: inMinutes(-day),
};

const data: Access = {
  users: [
    { name: "ann", created: inMinutes(-3 * day), enrolled: true },
    { name: "bo", created: inMinutes(-2 * day), enrolled: true },
    { name: "cy", created: inMinutes(-day), enrolled: false },
  ],
  bindings: [
    bind("b1", "ann", "admin", { kind: "global" }),
    bind("b2", "bo", "operator", inProd),
    bind("b3", "bo", "approver", inProd),
  ],
  tokens: [
    token,
    {
      id: "01JZXV5E2W8Q4N7M3K6T9R0PAC",
      user: "ann",
      grants: [global("admin")],
      operations: ["replicas.create", "replicas.delete"],
      created: inMinutes(-3 * day),
    },
    { ...token, id: "01JZXV5E2W8Q4N7M3K6T9R0PAD", expires: inMinutes(-1) },
  ],
  signingKeys: [
    signingKey,
    {
      ...signingKey,
      id: "f".repeat(32),
      kind: "openpgp",
      fingerprint: "4AEE18F83AFDEB23A4C5F2E1B0C9D8E7F6A5B4C3",
      created: inMinutes(-2 * day),
    },
    {
      ...signingKey,
      id: "e".repeat(32),
      user: "ann",
      fingerprint: "SHA256:p2QAMXNIC1TJYWeIOttrVc98/R1BUFWu3/LiyKgUfQM",
    },
  ],
};

/** Opens a part of Access for ann, an admin. */
function access(part: string, answer = data) {
  const server = new FakeServer().signIn("ann", [global("admin")]).on("access.get", () => answer);
  return openConsole(`/access/${part}`, server);
}

describe("the users", () => {
  test("are shown with their account, roles, tokens and signing keys", async () => {
    access("");
    const rows = rowsOf(await screen.findByRole("table", { name: "Users" }));
    expect(rows.map((row) => row.slice(0, 5))).toEqual([
      ["ann", "Enrolled", "admin (global)", "1", "1"],
      ["bo", "Enrolled", "operator (Environment prod)approver (Environment prod)", "2", "2"],
      ["cy", "Not enrolled", "None", "0", "0"],
    ]);
    expect(rows.map((row) => row[5]?.slice(-10))).toEqual([
      "3 days ago",
      "2 days ago",
      " 1 day ago",
    ]);
    screen.getByRole("button", {
      name: "Delete ann",
      description: "Nobody deletes their own account: another admin can.",
    });
    screen.getByRole("link", { name: "Users", current: "page" });
  });

  test("are filtered by name and by role", async () => {
    const { user } = access("users");
    const filter = await screen.findByRole("searchbox", { name: "Filter by name or role" });
    const names = () => screen.getAllByRole("rowheader").map(textOf);
    await user.type(filter, "PROD");
    expect(names()).toEqual(["bo"]);
    await user.clear(filter);
    await user.type(filter, "n");
    expect(names()).toEqual(["ann", "bo"]);
    await user.type(filter, "obody");
    screen.getByText("No user matches.");
  });

  test("show a hundred at once", async () => {
    const users = Array.from({ length: rowsAtOnce + 1 }, (_, index) => ({
      name: `u${index}`,
      created: inMinutes(-day),
      enrolled: true,
    }));
    const { user } = access("users", { ...data, users });
    await screen.findByText(/^Showing 100 of 101\./);
    await user.click(screen.getByRole("button", { name: "Show more" }));
    expect(screen.getAllByRole("rowheader")).toHaveLength(rowsAtOnce + 1);
  });
});

describe("creating a user", () => {
  test("takes a name and roles, and shows the enrollment token once", async () => {
    const page = access("users");
    const { user, server } = page;
    server.on("access.users.create", ({ body: { name } }) => ({
      name,
      enrollToken: "rzenroll1.abc",
      expires: inMinutes(60),
    }));
    await user.click(await screen.findByRole("button", { name: "Create user" }));
    const dialog = await dialogOf("Create user");
    await user.type(dialog.getByLabelText("User name"), "dee");
    await user.click(dialog.getByRole("button", { name: "Add a role" }));
    await user.click(dialog.getByRole("button", { name: "Add a role" }));
    const second = within(dialog.getByRole("group", { name: "Role 2" }));
    await user.selectOptions(second.getByLabelText("Role"), "operator");
    await user.selectOptions(second.getByLabelText("Scope"), "cluster");
    await user.click(dialog.getByRole("button", { name: "Remove role 3" }));
    await user.click(dialog.getByRole("button", { name: "Create user" }));
    second.getByText("Name the Cluster.");
    await user.type(second.getByLabelText("Cluster"), " prod-eu {Enter}");
    await giveCode(page);
    const created = await dialogOf("User dee is created");
    expect(server.inputs("access.users.create")).toMatchObject([
      {
        body: {
          name: "dee",
          grants: [
            { role: "viewer", scope: { kind: "global" } },
            { role: "operator", scope: { kind: "cluster", name: "prod-eu" } },
          ],
        },
      },
    ]);
    created.getByText("rzenroll1.abc");
    created.getByText("https://control.example:8090/console/enroll");
    await user.click(created.getByRole("button", { name: "Done" }));
    expect(screen.queryByText("rzenroll1.abc")).toBeNull();
  });

  test.each(["", "Dee", "-dee", "d".repeat(65), "dee@example"])(
    "refuses the name %j",
    async (name) => {
      const { user, server } = access("users");
      await user.click(await screen.findByRole("button", { name: "Create user" }));
      const dialog = await dialogOf("Create user");
      await user.type(dialog.getByLabelText("User name"), `${name}{Enter}`);
      dialog.getByText(
        "1 to 64 of a-z, 0-9, dot, underscore and hyphen, starting with a letter or a digit.",
      );
      expect(server.inputs("access.users.create")).toEqual([]);
    },
  );

  test("creates nobody when the dialog is left", async () => {
    const { user, server } = access("users");
    await user.click(await screen.findByRole("button", { name: "Create user" }));
    const dialog = await dialogOf("Create user");
    await user.type(dialog.getByLabelText("User name"), "dee");
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(server.inputs("access.users.create")).toEqual([]);
  });

  test("that fails says why and keeps what was filled in", async () => {
    const page = access("users");
    const { user, server } = page;
    server.on("access.users.create", () => refuse(400, "RZ-CP-025", "user bo exists"));
    await user.click(await screen.findByRole("button", { name: "Create user" }));
    const dialog = await dialogOf("Create user");
    await user.type(dialog.getByLabelText("User name"), "bo{Enter}");
    await giveCode(page);
    expect(textOf(await dialog.findByRole("alert"))).toContain("User bo exists.");
    expect(dialog.getByLabelText<HTMLInputElement>("User name").value).toBe("bo");
  });
});

test("deleting a user takes the typed name and a code", async () => {
  const page = access("users");
  const { user, server } = page;
  server.on("access.users.delete", () => {
    server.on("access.get", () => ({ ...data, users: data.users.slice(0, 1) }));
    return undefined;
  });
  await user.click(await screen.findByRole("button", { name: "Delete bo" }));
  const dialog = await dialogOf("Delete user bo");
  dialog.getByText(
    /^This signs bo out and deletes the account with its role bindings, API tokens and commit signing keys\./,
  );
  await user.type(dialog.getByLabelText("Type bo to confirm"), "bo{Enter}");
  await giveCode(page);
  await screen.findByText("Deleted user bo.");
  expect(server.inputs("access.users.delete")).toMatchObject([{ path: { name: "bo" } }]);
  expect(screen.queryByRole("button", { name: "Delete bo" })).toBeNull();
});

describe("the role bindings", () => {
  test("are shown, the user's own out of reach", async () => {
    const { user } = access("bindings");
    const own = "DeleteNobody edits their own bindings: another admin can.";
    expect(rowsOf(await screen.findByRole("table", { name: "Role bindings" }))).toEqual([
      ["ann", "admin", "global", own],
      ["bo", "operator", "Environment prod", "Delete"],
      ["bo", "approver", "Environment prod", "Delete"],
    ]);
    const filter = screen.getByRole("searchbox", { name: "Filter by user, role or scope" });
    await user.type(filter, "approver");
    expect(screen.getAllByRole("rowheader")).toHaveLength(1);
    await user.type(filter, "s");
    screen.getByText("No role binding matches.");
  });

  test("without any say so", async () => {
    access("bindings", { ...data, bindings: [] });
    await screen.findByText("No user has a role.");
  });

  test("are added for a user who has an account", async () => {
    const page = access("bindings");
    const { user, server } = page;
    server.on("access.bindings.create", ({ body }) => ({ id: "b4", ...body }));
    await user.click(await screen.findByRole("button", { name: "Bind a role" }));
    const dialog = await dialogOf("Bind a role");
    const name = dialog.getByRole<HTMLInputElement>("combobox", { name: "User" });
    expect([...(name.list?.options ?? [])].map(({ value }) => value)).toEqual(["bo", "cy"]);
    await user.type(name, "dee{Enter}");
    dialog.getByText("Choose a user who has an account.");
    await user.clear(name);
    await user.type(name, "ann{Enter}");
    dialog.getByText("Nobody edits their own bindings: another admin can.");
    await user.clear(name);
    await user.type(name, "cy");
    await user.selectOptions(dialog.getByLabelText("Role"), "editor");
    await user.selectOptions(dialog.getByLabelText("Scope"), "environment");
    await user.type(dialog.getByLabelText("Environment"), "staging{Enter}");
    await giveCode(page);
    await screen.findByText("cy has the role editor (Environment staging).");
    expect(server.inputs("access.bindings.create")).toMatchObject([
      { body: { user: "cy", role: "editor", scope: { kind: "environment", name: "staging" } } },
    ]);
  });

  test("that are refused say why and keep what was filled in", async () => {
    const page = access("bindings");
    const { user, server } = page;
    server.on("access.bindings.create", () => refuse(400, "RZ-CP-025", "user cy has this role"));
    await user.click(await screen.findByRole("button", { name: "Bind a role" }));
    const dialog = await dialogOf("Bind a role");
    await user.type(dialog.getByRole("combobox", { name: "User" }), "cy{Enter}");
    await giveCode(page);
    expect(textOf(await dialog.findByRole("alert"))).toContain("User cy has this role.");
    expect(dialog.getByRole<HTMLInputElement>("combobox", { name: "User" }).value).toBe("cy");
  });

  test("are deleted after a confirmation and a code", async () => {
    const page = access("bindings");
    const { user, server } = page;
    server.on("access.bindings.delete", () => undefined);
    const name = "Delete approver (Environment prod) of bo";
    await user.click(await screen.findByRole("button", { name }));
    const dialog = await dialogOf("Delete a role of bo");
    await user.click(dialog.getByRole("button", { name: "Delete binding" }));
    await giveCode(page);
    await screen.findByText("bo no longer has the role approver (Environment prod).");
    expect(server.inputs("access.bindings.delete")).toMatchObject([{ path: { id: "b3" } }]);
  });
});

describe("the API tokens", () => {
  test("are shown with what they may call and until when", async () => {
    const { user } = access("tokens");
    const rows = rowsOf(await screen.findByRole("table", { name: "API tokens" }));
    expect(rows.map(([id, who, roles, only]) => [id?.slice(-3), who, roles, only])).toEqual([
      ["PAB", "bo", "operator (Environment prod)", "All of its roles"],
      ["PAC", "ann", "admin (global)", "replicas.createreplicas.delete"],
      ["PAD", "bo", "operator (Environment prod)", "All of its roles"],
    ]);
    const expiries = rows.map((row) => row[5]);
    expect(expiries[0]).toMatch(/in 30 days$/);
    expect(expiries[1]).toBe("Never");
    expect(expiries[2]).toMatch(/1 min ago Expired$/);
    await user.type(screen.getByRole("searchbox", { name: "Filter by ID, user or role" }), "admin");
    expect(screen.getAllByRole("rowheader")).toHaveLength(1);
  });

  test("without any say so", async () => {
    access("tokens", { ...data, tokens: [] });
    await screen.findByText("No API token is issued.");
  });

  test("are revoked by their typed ID and a code", async () => {
    const page = access("tokens");
    const { user, server } = page;
    server.on("access.tokens.delete", () => undefined);
    await user.click(await screen.findByRole("button", { name: `Revoke ${token.id}` }));
    const dialog = await dialogOf("Revoke an API token");
    await user.type(dialog.getByLabelText(`Type ${token.id} to confirm`), `${token.id}{Enter}`);
    await giveCode(page);
    await screen.findByText(`Revoked API token ${token.id} of bo.`);
    expect(server.inputs("access.tokens.delete")).toMatchObject([{ path: { id: token.id } }]);
  });
});

describe("issuing an API token", () => {
  /** Opens the dialog and answers what it issues. */
  async function issuing(answer = data) {
    const page = access("tokens", answer);
    page.server.on("access.tokens.create", ({ body: { user, grants = [], days } }) => ({
      id: "t",
      user,
      grants,
      created: inMinutes(0),
      ...(days !== undefined && { expires: inMinutes(days * day) }),
      token: "rztoken1.abc",
    }));
    await page.user.click(await screen.findByRole("button", { name: "Issue an API token" }));
    return { ...page, page, dialog: await dialogOf("Issue an API token") };
  }

  test("gives it the user's roles for 90 days and shows it once", async () => {
    const { page, user, server, dialog } = await issuing();
    expect(dialog.getByLabelText<HTMLInputElement>("Days").value).toBe("90");
    await user.click(dialog.getByRole("button", { name: "Issue token" }));
    await giveCode(page);
    const issued = await dialogOf("The API token is issued");
    expect(server.inputs("access.tokens.create").map(({ body }) => body)).toEqual([
      { user: "ann", grants: [global("admin")], days: 90 },
    ]);
    issued.getByText("rztoken1.abc");
    issued.getByText(/^Store this token of ann where its user reads it from/);
    await user.click(issued.getByRole("button", { name: "Done" }));
    expect(screen.queryByText("rztoken1.abc")).toBeNull();
  });

  test("issues none when the dialog is left", async () => {
    const { user, server, dialog } = await issuing();
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(server.inputs("access.tokens.create")).toEqual([]);
  });

  test("offers only the roles that its issuer holds too", async () => {
    const { user, dialog } = await issuing();
    await user.selectOptions(dialog.getByLabelText("User"), "bo");
    const role = (name: string) => dialog.getByRole<HTMLInputElement>("checkbox", { name });
    expect(role("operator (Environment prod)").checked).toBe(true);
    const approver = role("approver (Environment prod)");
    expect([approver.disabled, approver.checked]).toEqual([true, false]);
    await user.selectOptions(dialog.getByLabelText("User"), "cy");
    dialog.getByText("cy has no role.");
  });

  test("needs a role, a lifetime the server takes, and an operation when it is limited", async () => {
    const { user, server, dialog } = await issuing();
    await user.click(dialog.getByRole("checkbox", { name: "admin (global)" }));
    await user.clear(dialog.getByLabelText("Days"));
    await user.type(dialog.getByLabelText("Days"), "366{Enter}");
    dialog.getByText("Choose at least one role.");
    dialog.getByText("1 to 365 days.");
    await user.click(dialog.getByRole("checkbox", { name: "admin (global)" }));
    await user.selectOptions(dialog.getByLabelText("What it may call"), "some");
    dialog.getByText("Choose at least one operation.");
    expect(server.inputs("access.tokens.create")).toEqual([]);
  });

  test("that is refused says why, and shows no token", async () => {
    const { page, user, server, dialog } = await issuing();
    server.on("access.tokens.create", () => refuse(400, "RZ-CP-025", "user ann is gone"));
    await user.click(dialog.getByRole("button", { name: "Issue token" }));
    await giveCode(page);
    expect(textOf(await dialog.findByRole("alert"))).toContain("User ann is gone.");
    expect(screen.queryByText("rztoken1.abc")).toBeNull();
  });

  test("limits it to operations that its roles allow", async () => {
    const { page, user, server, dialog } = await issuing();
    await user.selectOptions(dialog.getByLabelText("User"), "bo");
    await user.selectOptions(dialog.getByLabelText("What it may call"), "some");
    const operations = within(dialog.getByRole("group", { name: "Operations" }));
    expect(operations.queryByRole("checkbox", { name: "access.users.create" })).toBeNull();
    await user.click(operations.getByRole("checkbox", { name: "openapi.get" }));
    await user.click(dialog.getByRole("button", { name: "Issue token" }));
    await giveCode(page);
    await dialogOf("The API token is issued");
    expect(server.inputs("access.tokens.create")).toMatchObject([
      { body: { user: "bo", operations: ["openapi.get"] } },
    ]);
  });

  test("lets only the automation that replaces a replica have one without an end", async () => {
    const { page, user, server, dialog } = await issuing();
    await user.selectOptions(dialog.getByLabelText("Expiry"), "never");
    expect(dialog.queryByLabelText("Days")).toBeNull();
    await user.click(dialog.getByRole("button", { name: "Issue token" }));
    const why =
      "Only a token limited to trust.get, replicas.list, replicas.create and replicas.delete may never expire.";
    dialog.getByText(why);
    await user.selectOptions(dialog.getByLabelText("What it may call"), "some");
    await user.click(dialog.getByRole("checkbox", { name: "replicas.create" }));
    await user.click(dialog.getByRole("checkbox", { name: "replicas.transfer" }));
    dialog.getByText(why);
    await user.click(dialog.getByRole("checkbox", { name: "replicas.transfer" }));
    await user.click(dialog.getByRole("button", { name: "Issue token" }));
    await giveCode(page);
    const issued = await dialogOf("The API token is issued");
    issued.getByText(/never expires\.$/);
    expect(server.inputs("access.tokens.create").map(({ body }) => body)).toEqual([
      { user: "ann", grants: [global("admin")], operations: ["replicas.create"], never: true },
    ]);
  });
});

describe("the signing keys", () => {
  const publicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGN5 cy@laptop";

  /** Opens the dialog that registers a key, for a user and with a text already in it. */
  async function registering(name: string, text: string) {
    const page = access("signing-keys");
    await page.user.click(await screen.findByRole("button", { name: "Register a signing key" }));
    const dialog = await dialogOf("Register a signing key");
    if (name !== "") {
      await page.user.type(dialog.getByRole("combobox", { name: "User" }), name);
    }
    fireEvent.change(dialog.getByLabelText("Public key"), { target: { value: text } });
    return { page, ...page, dialog };
  }

  test("are shown by user, the oldest first", async () => {
    const { user } = access("signing-keys");
    const table = await screen.findByRole("table", { name: "Commit signing keys" });
    expect(rowsOf(table)).toEqual([
      [
        "ann",
        "SSH",
        "SHA256:p2QAMXNIC1TJYWeIOttrVc98/R1BUFWu3/LiyKgUfQMCopy",
        expect.stringMatching(/ 1 day ago$/),
        "Remove",
      ],
      [
        "bo",
        "OpenPGP",
        "4AEE18F83AFDEB23A4C5F2E1B0C9D8E7F6A5B4C3Copy",
        expect.stringMatching(/ 2 days ago$/),
        "Remove",
      ],
      [
        "bo",
        "SSH",
        `${signingKey.fingerprint}Copy`,
        expect.stringMatching(/ 1 day ago$/),
        "Remove",
      ],
    ]);
    const filter = screen.getByRole("searchbox", { name: "Filter by user, kind or fingerprint" });
    for (const [text, found] of [
      ["openpgp", 1],
      ["bo", 2],
      ["SHA256:uNiV", 1],
    ] as const) {
      await user.clear(filter);
      await user.type(filter, text);
      expect(screen.getAllByRole("rowheader")).toHaveLength(found);
    }
    await user.type(filter, "x");
    screen.getByText("No signing key matches.");
  });

  test("without any say so", async () => {
    access("signing-keys", { ...data, signingKeys: [] });
    await screen.findByText("No signing key is registered.");
  });

  test("are registered for a user, with a code", async () => {
    const { page, user, server, dialog } = await registering("cy", ` ${publicKey}\n`);
    const added = { ...signingKey, id: "c".repeat(32), user: "cy", fingerprint: "SHA256:cy" };
    server.on("access.signing-keys.create", () => {
      server.on("access.get", () => ({ ...data, signingKeys: [added] }));
      return added;
    });
    await user.click(dialog.getByRole("button", { name: "Register key" }));
    await giveCode(page);
    await screen.findByText("Registered signing key SHA256:cy of cy.");
    expect(server.inputs("access.signing-keys.create")).toMatchObject([
      { path: { name: "cy" }, body: { publicKey } },
    ]);
    await screen.findByRole("button", { name: "Remove SHA256:cy of cy" });
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  test.each([
    ["nobody", "", publicKey, "Choose a user who has an account."],
    ["a stranger", "dee", publicKey, "Choose a user who has an account."],
    ["no key", "cy", " \n", "Paste a public key."],
    [
      "a private key",
      "cy",
      ["-----BEGIN OPENSSH", "PRIVATE", "KEY-----"].join(" "),
      "This is a private key, which stays with its owner. Nothing was sent: paste the public key.",
    ],
    ["a text that is too long", "cy", "a".repeat(65_537), "At most 65,536 characters."],
  ])("are not registered with %s", async (_, name, text, message) => {
    const { user, server, dialog } = await registering(name, text);
    await user.click(dialog.getByRole("button", { name: "Register key" }));
    dialog.getByText(message);
    expect(server.calls.map((call) => call.name)).not.toContain("access.signing-keys.create");
    expect(screen.queryByRole("dialog", { name: "Confirm with a code" })).toBeNull();
  });

  test("that the server refuses stay in the form with the reason", async () => {
    const { page, user, server, dialog } = await registering("cy", publicKey);
    server.on("access.signing-keys.create", () =>
      refuse(400, "RZ-CP-025", "not a commit signing key: an RSA key of 1024 bits"),
    );
    await user.click(dialog.getByRole("button", { name: "Register key" }));
    await giveCode(page);
    expect(textOf(await dialog.findByRole("alert"))).toContain(
      "Not a commit signing key: an RSA key of 1024 bits.",
    );
    expect(dialog.getByLabelText<HTMLTextAreaElement>("Public key").value).toBe(publicKey);
  });

  test("are removed after a confirmation and a code", async () => {
    const page = access("signing-keys");
    const { user, server } = page;
    server.on("access.signing-keys.delete", () => undefined);
    await user.click(
      await screen.findByRole("button", { name: `Remove ${signingKey.fingerprint} of bo` }),
    );
    const dialog = await dialogOf("Remove a signing key of bo");
    dialog.getByText(/The Revisions there are keep their authors\./);
    await user.click(dialog.getByRole("button", { name: "Remove key" }));
    await giveCode(page);
    await screen.findByText(`Removed signing key ${signingKey.fingerprint} of bo.`);
    expect(server.inputs("access.signing-keys.delete")).toMatchObject([
      { path: { name: "bo", id: signingKey.id } },
    ]);
  });
});

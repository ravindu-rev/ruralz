// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { screen, within } from "@testing-library/react";
import { beforeEach, describe, expect, test, vi } from "vitest";
import type { Backup, Role } from "../../api/schema.gen";
import { backupParts } from "../../test/backup";
import { inMinutes } from "../../test/browser";
import { global, healthOf } from "../../test/data";
import { digestOf } from "../../test/fleet";
import { factsOf, openConsole, rowsOf, tableOf, textOf } from "../../test/render";
import { FakeServer, refuse } from "../../test/server";
import { signedOf } from "../../test/trust";
import { save } from "../../ui/save";

vi.mock("../../ui/save", () => ({ save: vi.fn() }));

const file = new Uint8Array(await new Blob(backupParts(2, 100)).arrayBuffer());
const name = "ruralz-control-01J9ZK3M7Q8R2T4V6X8Y0A1B2C.bak";

/** Returns what the audit log keeps of a backup that was taken some minutes ago. */
function backupOf(id: string, minutes: number, change: Partial<Backup> = {}): Backup {
  return {
    id,
    index: 1234,
    at: inMinutes(minutes),
    storeEpoch: "2026-12-01T09:00:00.000000001Z",
    digest: digestOf("d"),
    size: 5_242_880,
    recipients: [digestOf("1")],
    by: "user ann",
    ...change,
  };
}

const newest = backupOf("01J9ZK3M7Q8R2T4V6X8Y0A1B2C", -1, {
  recipients: [digestOf("1"), digestOf("2")],
});
const older = backupOf("01J9ZK3M7Q8R2T4V6X8Y0A1B2B", -600, {
  by: "token 01J9ZK3M7Q8R2T4V6X8Y0A1B2A of ann",
});

function backups(answer: { backups: readonly Backup[]; next?: string }, role: Role = "admin") {
  const server = new FakeServer()
    .signIn("ann", [global(role)])
    .on("replicas.health", () => healthOf(["a"]))
    .on("replicas.list", () => ({ replicas: [] }))
    .on("backup.list", () => answer);
  return openConsole("/settings/backups", server);
}

/** The answer of a backup, whole unless its content is given. */
function fileOf(content: BodyInit = file): Response {
  return new Response(content, {
    headers: { "Content-Disposition": `attachment; filename="${name}"` },
  });
}

beforeEach(() => {
  vi.mocked(save).mockClear();
});

describe("the backups", () => {
  test("are listed newest first, with who took them and what they hold", async () => {
    const { user } = backups({ backups: [newest, older] });
    const table = await tableOf("Backups, newest first");
    expect(rowsOf(table).map((row) => row.slice(0, 6))).toEqual([
      [
        newest.id,
        expect.stringMatching(/ 1 min ago$/),
        "user ann",
        "1234",
        "5.0 MiB",
        "2 public keys",
      ],
      [
        older.id,
        expect.stringMatching(/ 10 h ago$/),
        "token 01J9ZK3M7Q8R2T4V6X8Y0A1B2A of ann",
        "1234",
        "5.0 MiB",
        "1 public key",
      ],
    ]);
    const [details] = within(table).getAllByRole("button", { name: /Details/ });
    if (details === undefined) {
      throw new Error("the row has no details");
    }
    await user.click(details);
    expect(factsOf(table)).toEqual({
      "Public keys": "sha256:111111111111…Copysha256:222222222222…Copy",
      "Store epoch": expect.stringMatching(/ 21 days ago$/) as string,
      "Header digest": "sha256:dddddddddddd…Copy",
    });
  });

  test("are read page by page", async () => {
    const { user, server } = backups({ backups: [newest], next: "c-1" });
    await tableOf("Backups, newest first");
    server.on("backup.list", ({ query }) =>
      query?.cursor === "c-1" ? { backups: [older] } : { backups: [newest], next: "c-1" },
    );
    await user.click(screen.getByRole("button", { name: "Show more" }));
    await screen.findByText(older.id);
  });

  test("that nobody took are none", async () => {
    backups({ backups: [] });
    await screen.findByText("No backup was taken that the audit log still tells of.");
  });

  test("are for an admin alone", async () => {
    backups({ backups: [] }, "viewer");
    await screen.findByText(/^Needs the admin role, bound globally\./);
    expect(screen.queryByRole("button", { name: "Back up now" })).toBeNull();
  });
});

describe("taking a backup", () => {
  test("saves the file, lists it and tells of the list that belongs beside it", async () => {
    const { user, server } = backups({ backups: [older] });
    server.on("backup.create", () => {
      server.on("backup.list", () => ({ backups: [newest, older] }));
      return fileOf();
    });
    await user.click(await screen.findByRole("button", { name: "Back up now" }));
    const saved = (await screen.findByText(/^Your browser saved/)).closest(".notice");
    expect(textOf(saved)).toBe(
      `Your browser saved ${name}, 129 KiB. Now download the Node revocation list and keep it beside the backup: after a restore without that list every Node enrolls again.`,
    );
    expect(vi.mocked(save).mock.calls.map(([, to]) => to)).toEqual([name]);
    await screen.findByText(newest.id);
  });

  test("goes on when the user leaves, and is found again", async () => {
    let body: ReadableStreamDefaultController<Uint8Array> | undefined;
    const { user, server } = backups({ backups: [older] });
    server.on("backup.create", () =>
      fileOf(
        new ReadableStream<Uint8Array>({
          start(controller) {
            body = controller;
          },
        }),
      ),
    );
    await user.click(await screen.findByRole("button", { name: "Back up now" }));
    await screen.findByText(/^The backup is under way/);
    body?.enqueue(file.slice(0, 102_400));
    await screen.findByText(/100 KiB so far\.$/);
    await user.click(screen.getByRole("link", { name: "Replicas" }));
    await user.click(await screen.findByRole("link", { name: "Backups" }));
    await screen.findByText(/100 KiB so far\.$/);
    await user.click(screen.getByRole("link", { name: "Replicas" }));
    body?.enqueue(file.slice(102_400));
    body?.close();
    await screen.findByText(`Backup ${name} is saved.`);
    expect(save).toHaveBeenCalledTimes(1);
  });

  test("without a signing key leads to the keys", async () => {
    const { user, server } = backups({ backups: [] });
    server.on("backup.create", () => refuse(503, "RZ-CP-014", "no online key signs"));
    await user.click(await screen.findByRole("button", { name: "Back up now" }));
    const alert = await screen.findByRole("alert");
    expect(textOf(alert)).toContain("No online key signs. RZ-CP-014");
    expect(within(alert).getByRole("link", { name: "Keys in Settings" }).getAttribute("href")).toBe(
      "/console/settings/keys",
    );
    expect(save).not.toHaveBeenCalled();
  });

  test("without a public key to encrypt to says what is missing", async () => {
    const { user, server } = backups({ backups: [] });
    server.on("backup.create", () =>
      refuse(422, "RZ-CP-015", "backup.recipientFiles[] names no public key"),
    );
    await user.click(await screen.findByRole("button", { name: "Back up now" }));
    expect(textOf(await screen.findByRole("alert"))).toContain(
      "backup.recipientFiles[] names no public key. RZ-CP-015",
    );
  });
});

describe("the Node revocation list", () => {
  const signed = signedOf({ index: 1300, nodes: [] }, digestOf("1"));

  test("is saved as ruralz control restore takes it", async () => {
    const { user, server } = backups({ backups: [newest] });
    server.on("backup.revocation-list", () => signed);
    await user.click(
      await screen.findByRole("button", { name: "Download the Node revocation list" }),
    );
    await vi.waitFor(() => {
      expect(save).toHaveBeenCalledTimes(1);
    });
    const [content, to] = vi.mocked(save).mock.calls[0] ?? [];
    expect(to).toBe("ruralz-control.revoked");
    expect(JSON.parse((await content?.text()) ?? "")).toEqual(signed);
  });

  test("that is too large is refused with the reason", async () => {
    const { user, server } = backups({ backups: [newest] });
    server.on("backup.revocation-list", () =>
      refuse(422, "RZ-CP-015", "the Node revocation list is larger than 1 MiB"),
    );
    await user.click(
      await screen.findByRole("button", { name: "Download the Node revocation list" }),
    );
    expect(textOf(await screen.findByRole("alert"))).toContain(
      "The Node revocation list is larger than 1 MiB. RZ-CP-015",
    );
    expect(save).not.toHaveBeenCalled();
  });
});

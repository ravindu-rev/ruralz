// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { fireEvent, screen, within } from "@testing-library/react";
import { describe, expect, test } from "vitest";
import type { AuditEntry, AuditRecord } from "../../api/schema.gen";
import { inMinutes } from "../../test/browser";
import { global } from "../../test/data";
import { openConsole, rowsOf, textOf } from "../../test/render";
import { FakeServer, refuse } from "../../test/server";
import { localText, utcText } from "../../ui/timeText";

const token = "01JZXV5E2W8Q4N7M3K6T9R0PAB";
const digest = `sha256:${"ab".repeat(32)}`;

/** Returns an entry, which was committed as many minutes ago as entries follow it. */
function entry(seq: number, record: Partial<AuditRecord> = {}): AuditEntry {
  const at = inMinutes(seq - 100);
  return {
    seq,
    index: 1_000 + seq,
    at,
    sealed: seq < 98,
    entry: {
      time: at,
      actor: { kind: "user", name: "ann" },
      action: "user.changed",
      result: "success",
      ...record,
    },
  };
}

/** Opens the audit log for an auditor. */
function audit(search: string, entries: readonly AuditEntry[], next?: string) {
  const server = new FakeServer()
    .signIn("audrey", [global("auditor")])
    .on("audit.list", () => ({ entries, ...(next !== undefined && { next }) }));
  return openConsole(`/audit${search}`, server);
}

const table = () => screen.findByRole("table", { name: "Audit entries, newest first" });

describe("the audit log", () => {
  test("lists who did what to what, and whether it worked", async () => {
    audit("", [
      entry(100, { target: "user:bo" }),
      entry(99, {
        action: "session.failed",
        actor: { kind: "token", name: `${token} of ann` },
        result: "failure",
      }),
    ]);
    expect(rowsOf(await table())).toEqual([
      [localText(Date.parse(inMinutes(0))), "user.changed", "ann", "user:bo", "Success", "Details"],
      [
        localText(Date.parse(inMinutes(-1))),
        "session.failed",
        `${token} of ann (token)`,
        "",
        "Failure",
        "Details",
      ],
    ]);
    expect(screen.getByText(token).tagName).toBe("CODE");
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
  });

  test("shows all that an entry records on request", async () => {
    const record: Partial<AuditRecord> = {
      role: "admin",
      source: "192.0.2.7",
      target: "user:bo",
      digests: [digest],
    };
    const { user } = audit("", [entry(97, record)]);
    await user.click(await screen.findByRole("button", { name: "Details of entry 97" }));
    const facts = screen.getAllByRole("term").map((term) => {
      return [textOf(term), textOf(term.nextElementSibling)];
    });
    const at = Date.parse(inMinutes(-3));
    const time = `${localText(at)} 3 min ago, ${utcText(at)}`;
    expect(facts).toEqual([
      ["Sequence number", "97"],
      ["Raft index", "1097"],
      ["Committed", time],
      ["Recorded", time],
      ["Chain", "Sealed in a segment"],
      ["Actor", "ann (user)"],
      ["Role", "admin"],
      ["Client address", "192.0.2.7"],
      ["Target", "user:bo"],
      ["Digests", "sha256:abababababab…Copy"],
    ]);
  });

  test("tells a user from an actor that chose the same name, and says when none is named", async () => {
    audit("", [
      entry(100, { actor: { kind: "user", name: "ann" } }),
      entry(99, { action: "crd.changed", actor: { kind: "kubernetes", name: "ann" } }),
      entry(98, { action: "crd.changed", actor: { kind: "kubernetes", name: "" } }),
    ]);
    expect(rowsOf(await table()).map((row) => row[2])).toEqual([
      "ann",
      "ann (kubernetes)",
      "Not named (kubernetes)",
    ]);
  });

  test("says that an entry of the open segment is not sealed", async () => {
    const { user } = audit("", [entry(99)]);
    await user.click(await screen.findByRole("button", { name: "Details of entry 99" }));
    screen.getByText("Not sealed yet");
  });

  test("without a match says so", async () => {
    audit("?actor=nobody", []);
    await screen.findByText("No entry matches.");
  });

  test("shows older entries on request, and tries them again after a failure", async () => {
    const { user, server } = audit("?action=user.changed", [entry(100), entry(99)], "99");
    await table();
    server.on("audit.list", () => refuse(503, "RZ-CP-010", "this replica restores its state"));
    await user.click(screen.getByRole("button", { name: "Show more" }));
    expect(textOf(await screen.findByRole("alert"))).toMatch(
      /^Reading the audit log failed, this is from .*\. This replica restores its state\./,
    );
    screen.getByText("The last read failed, as said above.");
    server.on("audit.list", ({ query }) =>
      query?.cursor === undefined
        ? { entries: [entry(100), entry(99)], next: "99" }
        : { entries: [entry(98)] },
    );
    await user.click(screen.getByRole("button", { name: "Try again" }));
    await screen.findByRole("button", { name: "Details of entry 98" });
    expect(screen.getAllByRole("rowheader")).toHaveLength(3);
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
    expect(server.inputs("audit.list").map(({ query }) => query)).toEqual([
      { action: "user.changed" },
      { action: "user.changed", cursor: "99" },
      { action: "user.changed" },
      { action: "user.changed", cursor: "99" },
    ]);
  });

  test("is read again on request", async () => {
    const { user, server } = audit("", [entry(100)]);
    await table();
    server.on("audit.list", () => ({ entries: [entry(101), entry(100)] }));
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    await screen.findByRole("button", { name: "Details of entry 101" });
  });
});

describe("the filter", () => {
  test("goes into the address, which a colleague can open, and out of it", async () => {
    const { user, server, services } = audit("", [entry(100)]);
    await table();
    const form = within(screen.getByRole("form", { name: "Filter the audit log" }));
    await user.selectOptions(form.getByLabelText("Action"), "user.changed");
    await user.type(form.getByLabelText("Actor, whole name"), " ann ");
    fireEvent.change(form.getByLabelText("From"), { target: { value: "2026-12-22T08:00" } });
    fireEvent.change(form.getByLabelText("Before"), { target: { value: "2026-12-22T09:00" } });
    expect(server.inputs("audit.list")).toHaveLength(1);
    await user.click(form.getByRole("button", { name: "Filter" }));
    const query = {
      action: "user.changed",
      actor: "ann",
      since: new Date(2026, 11, 22, 8).toISOString(),
      until: new Date(2026, 11, 22, 9).toISOString(),
    };
    expect(services.router.getSnapshot().search).toBe(`?${new URLSearchParams(query).toString()}`);
    expect(server.inputs("audit.list").at(-1)?.query).toEqual(query);
    const link = screen.getByRole<HTMLAnchorElement>("link", { name: "Export" });
    expect(link.getAttribute("href")).toBe(
      `/api/v1/audit/export?${new URLSearchParams(query).toString()}`,
    );
    expect(link.download).toBe("audit.ndjson");
    await user.click(screen.getByRole("button", { name: "Clear" }));
    expect(services.router.getSnapshot().search).toBe("");
    expect(server.inputs("audit.list").at(-1)?.query).toEqual({});
    expect(screen.getByLabelText<HTMLInputElement>("Actor, whole name").value).toBe("");
  });

  test("takes an actor as the list shows it, with its kind", async () => {
    const helm = entry(99, { action: "crd.changed", actor: { kind: "kubernetes", name: "helm" } });
    const { user, server, services } = audit("", [helm]);
    expect(rowsOf(await table()).map((row) => row[2])).toEqual(["helm (kubernetes)"]);
    const field = () => screen.getByLabelText<HTMLInputElement>("Actor, whole name");
    await user.type(field(), "helm (kubernetes){Enter}");
    expect(services.router.getSnapshot().search).toBe("?actor=helm");
    expect(server.inputs("audit.list").at(-1)?.query).toEqual({ actor: "helm" });
    expect(field().value).toBe("helm");
  });

  test("stands in the fields when the address has one", async () => {
    const since = new Date(2026, 11, 22, 8).toISOString();
    audit(`?action=session.failed&actor=ann&since=${since}`, [entry(100)]);
    await table();
    expect(screen.getByLabelText<HTMLSelectElement>("Action").value).toBe("session.failed");
    expect(screen.getByLabelText<HTMLInputElement>("Actor, whole name").value).toBe("ann");
    expect(screen.getByLabelText<HTMLInputElement>("From").value).toBe("2026-12-22T08:00");
  });

  test("ends after it starts", async () => {
    const { user, server } = audit("", [entry(100)]);
    await table();
    const at = { target: { value: "2026-12-22T08:00" } };
    fireEvent.change(screen.getByLabelText("From"), at);
    fireEvent.change(screen.getByLabelText("Before"), at);
    await user.click(screen.getByRole("button", { name: "Filter" }));
    screen.getByText("This is not after the start.");
    expect(server.inputs("audit.list")).toHaveLength(1);
  });
});

describe("verifying the chain", () => {
  const result = { segments: 2, entries: 100, firstSeq: 1, lastSeq: 100 };

  test("tells that it is intact, with the head to compare", async () => {
    const { user, server } = audit("", [entry(100)]);
    server.on("audit.verify", () => ({ ...result, ok: true, head: digest, problems: [] }));
    await user.click(await screen.findByRole("button", { name: "Verify the chain" }));
    await screen.findByText("The chain is intact: 100 entries, from 1 to 100, 2 sealed segments.");
    screen.getByRole("button", { name: "Copy the head's digest" });
  });

  test("tells where it is broken", async () => {
    const { user, server } = audit("", [entry(100)]);
    const problem = "segment 2 does not chain to segment 1";
    server.on("audit.verify", () => ({ ...result, ok: false, problems: [problem] }));
    await user.click(await screen.findByRole("button", { name: "Verify the chain" }));
    await screen.findByText("The chain is broken.");
    screen.getByText(problem);
  });

  test("that fails tells why", async () => {
    const { user, server } = audit("", [entry(100)]);
    server.on("audit.verify", () => refuse(500, "RZ-CP-024", "a segment cannot be read"));
    await user.click(await screen.findByRole("button", { name: "Verify the chain" }));
    expect(textOf(await screen.findByRole("alert"))).toContain(
      "Verifying failed. A segment cannot be read.",
    );
  });
});

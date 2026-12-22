// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { screen, within } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import { ProblemError } from "../api/errors";
import type { OperationName } from "../api/schema.gen";
import { global } from "../test/data";
import { giveCode, renderWith, textOf } from "../test/render";
import { FakeServer, refuse } from "../test/server";
import { useAction } from "./action";
import { StepUpDialog } from "./StepUpDialog";

const onDone = vi.fn();

/** A button that deletes a user, which needs a code, and one that transfers the lead, which does not. */
function Example() {
  const remove = useAction("access.users.delete", onDone);
  const transfer = useAction("replicas.transfer", onDone);
  return (
    <>
      <button
        type="button"
        onClick={() => {
          remove.run({ path: { name: "bo" } }, "Delete user bo");
        }}
      >
        Delete {remove.busy ? "runs" : "rests"}
      </button>
      <button
        type="button"
        onClick={() => {
          transfer.run({ path: { serverId: "s-1" } }, "Transfer leadership");
        }}
      >
        Transfer {transfer.busy ? "runs" : "rests"}
      </button>
      <p>{remove.error?.message ?? transfer.error?.message ?? "No failure"}</p>
      <StepUpDialog />
    </>
  );
}

/** Renders the example for an admin whose operations work. */
function example() {
  onDone.mockClear();
  const server = new FakeServer()
    .signIn("ann", [global("admin")])
    .on("access.users.delete", () => undefined)
    .on("replicas.transfer", () => undefined);
  return renderWith(<Example />, server);
}

const calls = (server: FakeServer, name: OperationName) => server.inputs(name).length;

test("an operation that needs no code runs at once", async () => {
  const { user, server } = example();
  await user.click(screen.getByRole("button", { name: "Transfer rests" }));
  await vi.waitFor(() => {
    expect(onDone).toHaveBeenCalledExactlyOnceWith(undefined);
  });
  expect(server.inputs("replicas.transfer")).toMatchObject([{ path: { serverId: "s-1" } }]);
  expect(server.calls[0]?.headers.has("X-Ruralz-TOTP")).toBe(false);
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("an operation that needs a code asks for one first", async () => {
  const page = example();
  const { user, server } = page;
  await user.click(screen.getByRole("button", { name: "Delete rests" }));
  const dialog = await screen.findByRole("dialog", { name: "Confirm with a code" });
  within(dialog).getByText("Delete user bo: this needs a new code from your authenticator app.");
  expect(server.calls).toEqual([]);
  await giveCode(page);
  await vi.waitFor(() => {
    expect(onDone).toHaveBeenCalledTimes(1);
  });
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(calls(server, "access.users.delete")).toBe(1);
  screen.getByRole("button", { name: "Delete rests" });
});

test("a code has six digits, with or without spaces", async () => {
  const { user, server } = example();
  await user.click(screen.getByRole("button", { name: "Delete rests" }));
  const code = await screen.findByLabelText("Code");
  await user.type(code, "12345{Enter}");
  screen.getByText("The code has 6 digits.");
  expect(server.calls).toEqual([]);
  const right = server.code();
  await user.clear(code);
  await user.type(code, ` ${right.slice(0, 3)} ${right.slice(3)} {Enter}`);
  await vi.waitFor(() => {
    expect(onDone).toHaveBeenCalledTimes(1);
  });
  expect(server.calls[0]?.headers.get("X-Ruralz-TOTP")).toBe(right);
});

test("a refused code is asked for again", async () => {
  const page = example();
  const { user, server } = page;
  await user.click(screen.getByRole("button", { name: "Delete rests" }));
  await user.type(await screen.findByLabelText("Code"), "999999{Enter}");
  expect(textOf(await screen.findByRole("alert"))).toBe(
    "Ruralz Control refused that code. Wait for the next one.",
  );
  expect(screen.getByLabelText<HTMLInputElement>("Code").value).toBe("");
  await giveCode(page);
  await vi.waitFor(() => {
    expect(onDone).toHaveBeenCalledTimes(1);
  });
  expect(calls(server, "access.users.delete")).toBe(2);
});

test("closing the question runs nothing and is no failure", async () => {
  const { user, server } = example();
  await user.click(screen.getByRole("button", { name: "Delete rests" }));
  await user.click(await screen.findByRole("button", { name: "Cancel" }));
  await screen.findByRole("button", { name: "Delete rests" });
  screen.getByText("No failure");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(server.calls).toEqual([]);
  expect(onDone).not.toHaveBeenCalled();
});

test("a failure is told until the next try", async () => {
  const { user, server } = example();
  server.on("replicas.transfer", () => refuse(503, "RZ-CP-004", "no leader"));
  await user.click(screen.getByRole("button", { name: "Transfer rests" }));
  await screen.findByText("No leader.");
  expect(onDone).not.toHaveBeenCalled();
  server.on("replicas.transfer", () => undefined);
  await user.click(screen.getByRole("button", { name: "Transfer rests" }));
  await screen.findByText("No failure");
});

test("a second click does nothing while the first runs", async () => {
  const { user, server } = example();
  let finish: () => void = vi.fn();
  server.on(
    "replicas.transfer",
    () =>
      new Promise((resolve) => {
        finish = () => {
          resolve(undefined);
        };
      }),
  );
  await user.click(screen.getByRole("button", { name: "Transfer rests" }));
  await user.click(await screen.findByRole("button", { name: "Transfer runs" }));
  expect(calls(server, "replicas.transfer")).toBe(1);
  finish();
  await screen.findByRole("button", { name: "Transfer rests" });
  expect(onDone).toHaveBeenCalledTimes(1);
});

test("a refusal that is an answer of its own is no failure", async () => {
  const taken: string[] = [];
  function Start() {
    const start = useAction("rollouts.start", onDone, {
      takes: (error) => {
        if (error instanceof ProblemError && error.rollout !== undefined) {
          taken.push(error.rollout);
          return true;
        }
        return false;
      },
    });
    return (
      <>
        <button
          type="button"
          onClick={() => {
            start.run({ body: { cluster: "prod-eu", digest: "sha256:0" } }, "Revert");
          }}
        >
          Start {start.busy ? "runs" : "rests"}
        </button>
        <p>{start.error?.message ?? "No failure"}</p>
        <StepUpDialog />
      </>
    );
  }
  onDone.mockClear();
  let answers = [
    refuse(409, "RZ-CP-006", "waits for another approver", { rollout: "r-1" }),
    refuse(409, "RZ-CP-009", "another Rollout is active"),
  ];
  const server = new FakeServer().signIn("ann", [global("operator")]).on("rollouts.start", () => {
    const [next, ...rest] = answers;
    answers = rest;
    return next ?? refuse(500, "RZ-CP-020", "no more answers");
  });
  const page = renderWith(<Start />, server);
  await page.user.click(screen.getByRole("button", { name: "Start rests" }));
  await giveCode(page);
  await vi.waitFor(() => {
    expect(taken).toEqual(["r-1"]);
  });
  await screen.findByRole("button", { name: "Start rests" });
  screen.getByText("No failure");
  await page.user.click(screen.getByRole("button", { name: "Start rests" }));
  await giveCode(page);
  await screen.findByText("Another Rollout is active.");
  expect(taken).toEqual(["r-1"]);
  expect(onDone).not.toHaveBeenCalled();
});

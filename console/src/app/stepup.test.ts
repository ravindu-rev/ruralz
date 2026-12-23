// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test, vi } from "vitest";
import { ProblemError } from "../api/errors";
import { Cancelled, StepUp } from "./stepup";

const refused = new ProblemError({
  title: "Forbidden",
  status: 403,
  code: "RZ-CP-007",
  requestId: "r",
  stepUp: true,
});

/** Lets the promises that are settled run what waits for them. */
async function turn(): Promise<void> {
  await new Promise((resolve) => setTimeout(resolve));
}

test("an operation that needs no code runs at once", async () => {
  const stepUp = new StepUp();
  const call = vi.fn(() => Promise.resolve("done"));
  await expect(stepUp.run("Transfer", false, call)).resolves.toBe("done");
  expect(call).toHaveBeenCalledExactlyOnceWith();
  expect(stepUp.getSnapshot()).toBeUndefined();
});

test("an operation that needs a code runs with the one the user gives", async () => {
  const stepUp = new StepUp();
  let finish: (value: string) => void = vi.fn();
  const call = vi.fn(() => new Promise<string>((resolve) => (finish = resolve)));
  const run = stepUp.run("Delete user ann", true, call);
  expect(stepUp.getSnapshot()).toEqual({ label: "Delete user ann", refused: false, busy: false });
  expect(call).not.toHaveBeenCalled();
  stepUp.submit("111111");
  await turn();
  expect(call).toHaveBeenCalledExactlyOnceWith("111111");
  expect(stepUp.getSnapshot()).toMatchObject({ busy: true });
  finish("done");
  await expect(run).resolves.toBe("done");
  expect(stepUp.getSnapshot()).toBeUndefined();
});

test("asks when only the answer says that a code is needed", async () => {
  const stepUp = new StepUp();
  const call = vi.fn((totp?: string) =>
    totp === undefined ? Promise.reject(refused) : Promise.resolve("done"),
  );
  const run = stepUp.run("Upload trust", false, call);
  await turn();
  expect(stepUp.getSnapshot()).toMatchObject({ refused: false, busy: false });
  stepUp.submit("111111");
  await expect(run).resolves.toBe("done");
});

test("asks again while the code is refused", async () => {
  const stepUp = new StepUp();
  const call = vi.fn((totp?: string) =>
    totp === "333333" ? Promise.resolve("done") : Promise.reject(refused),
  );
  const run = stepUp.run("Delete user ann", true, call);
  for (const code of ["111111", "222222"]) {
    stepUp.submit(code);
    await turn();
    expect(stepUp.getSnapshot()).toMatchObject({ refused: true, busy: false });
  }
  stepUp.submit("333333");
  await expect(run).resolves.toBe("done");
});

test("passes any other failure on and closes the question", async () => {
  const stepUp = new StepUp();
  const failure = new Error("no leader");
  const run = stepUp.run("Delete user ann", true, () => Promise.reject(failure));
  stepUp.submit("111111");
  await expect(run).rejects.toBe(failure);
  expect(stepUp.getSnapshot()).toBeUndefined();
});

test("runs nothing when the user closes the question", async () => {
  const stepUp = new StepUp();
  const call = vi.fn(() => Promise.resolve("done"));
  const run = stepUp.run("Delete user ann", true, call);
  stepUp.cancel();
  await expect(run).rejects.toBeInstanceOf(Cancelled);
  expect(call).not.toHaveBeenCalled();
  expect(stepUp.getSnapshot()).toBeUndefined();
});

test("takes neither a second code nor a cancel while the operation runs", async () => {
  const stepUp = new StepUp();
  let finish: (value: string) => void = vi.fn();
  const call = vi.fn(() => new Promise<string>((resolve) => (finish = resolve)));
  const run = stepUp.run("Delete user ann", true, call);
  stepUp.submit("111111");
  await turn();
  stepUp.submit("222222");
  stepUp.cancel();
  await turn();
  expect(call).toHaveBeenCalledExactlyOnceWith("111111");
  finish("done");
  await expect(run).resolves.toBe("done");
});

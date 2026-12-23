// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import { inMinutes } from "../test/browser";
import { omit, sourceOf } from "../test/fleet";
import { approvalsText, ownRefusal } from "./approval";

const by = (user: string) => ({ user, at: inMinutes(-1) });

test("approvals are counted with who gave them", () => {
  expect(approvalsText([], 1)).toBe("0 of 1 approval");
  expect(approvalsText([by("bo")], 2)).toBe("1 of 2 approvals, by bo");
  expect(approvalsText([by("bo"), by("cy")], 2)).toBe("2 of 2 approvals, by bo and cy");
});

test("nobody approves what is their own, and nobody twice", () => {
  const change = { source: sourceOf(), approvals: [by("bo")], askedBy: "cy" };
  expect(ownRefusal("ana", change)).toBe("You authored this change, so someone else approves it.");
  expect(ownRefusal("cy", change)).toBe("You asked for this, so someone else approves it.");
  expect(ownRefusal("bo", change)).toBe("You approved it already: it waits for someone else.");
  expect(ownRefusal("dan", change)).toBeUndefined();
  // An author the source ties to no user blocks nobody by a name that anyone may take.
  const spoofed = { ...change, source: sourceOf({ authors: [{ name: "dan" }] }) };
  expect(ownRefusal("dan", spoofed)).toBeUndefined();
  expect(ownRefusal("dan", { ...change, source: omit(sourceOf(), "authors") })).toBeUndefined();
});

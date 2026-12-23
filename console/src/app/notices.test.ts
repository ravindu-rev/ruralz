// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test, vi } from "vitest";
import { Notices } from "./notices";

test("holds the last message until it is cleared", () => {
  const notices = new Notices();
  const listener = vi.fn();
  notices.subscribe(listener);
  notices.done("Deleted user ann.");
  expect(notices.getSnapshot()).toEqual({ text: "Deleted user ann.", tone: "ok" });
  notices.failed("You are still signed in.");
  expect(notices.getSnapshot()).toEqual({ text: "You are still signed in.", tone: "bad" });
  notices.clear();
  expect(notices.getSnapshot()).toBeUndefined();
  listener.mockClear();
  notices.clear();
  expect(listener).not.toHaveBeenCalled();
});

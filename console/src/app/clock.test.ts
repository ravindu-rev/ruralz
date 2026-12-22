// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, expect, test, vi } from "vitest";
import { now, setHidden } from "../test/browser";
import { Clock } from "./clock";

beforeEach(() => {
  vi.useFakeTimers({ now });
});

test("moves every second while someone looks at it", () => {
  const clock = new Clock();
  const leave = clock.subscribe(vi.fn());
  vi.advanceTimersByTime(3_000);
  expect(clock.getSnapshot()).toBe(now + 3_000);
  leave();
  vi.advanceTimersByTime(3_000);
  expect(clock.getSnapshot()).toBe(now + 3_000);
  clock.subscribe(vi.fn());
  expect(clock.getSnapshot()).toBe(now + 6_000);
});

test("rests in a hidden tab", () => {
  const clock = new Clock();
  clock.subscribe(vi.fn());
  setHidden(true);
  vi.advanceTimersByTime(3_000);
  expect(clock.getSnapshot()).toBe(now);
});

test("goes by the server's time", () => {
  const clock = new Clock();
  clock.subscribe(vi.fn());
  clock.sync(now + 3_600_000);
  expect(clock.getSnapshot()).toBe(now + 3_600_000);
  vi.advanceTimersByTime(1_000);
  expect(clock.getSnapshot()).toBe(now + 3_601_000);
});

test("does not shake with the age of an answer", () => {
  const clock = new Clock();
  clock.subscribe(vi.fn());
  clock.sync(now - 4_000);
  expect(clock.getSnapshot()).toBe(now);
  clock.sync(now - 60_000);
  clock.sync(now - 58_000);
  expect(clock.getSnapshot()).toBe(now - 60_000);
});

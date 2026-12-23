// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, expect, onTestFinished, test, vi } from "vitest";
import { now } from "../test/browser";
import { Activity, idleLimit, idleWarning } from "./activity";

const key = "ruralz-console-input";

beforeEach(() => {
  vi.useFakeTimers({ now });
});

/** Returns an activity that runs, begun with input. */
function watched() {
  const activity = new Activity();
  const onIdle = vi.fn();
  activity.onIdle = onIdle;
  activity.touch();
  const leave = activity.subscribe(vi.fn());
  onTestFinished(leave);
  return { activity, onIdle, leave };
}

test("warns 2 minutes before it ends a session without input for 30", () => {
  const { activity, onIdle } = watched();
  vi.advanceTimersByTime(idleLimit - idleWarning - 1);
  expect(activity.getSnapshot()).toBeUndefined();
  vi.advanceTimersByTime(1);
  expect(activity.getSnapshot()).toBe(120_000);
  vi.advanceTimersByTime(1_000);
  expect(activity.getSnapshot()).toBe(119_000);
  vi.advanceTimersByTime(118_999);
  expect(onIdle).not.toHaveBeenCalled();
  vi.advanceTimersByTime(1);
  expect(onIdle).toHaveBeenCalledTimes(1);
});

test.each(["keydown", "pointerdown", "pointermove", "wheel"])("%s is input", (input) => {
  const { activity, onIdle } = watched();
  vi.advanceTimersByTime(idleLimit - 1_000);
  expect(activity.getSnapshot()).toBe(1_000);
  window.dispatchEvent(new Event(input));
  expect(activity.getSnapshot()).toBeUndefined();
  vi.advanceTimersByTime(idleLimit - 1);
  expect(onIdle).not.toHaveBeenCalled();
  vi.advanceTimersByTime(1);
  expect(onIdle).toHaveBeenCalledTimes(1);
});

test("input is written down every 5 seconds at most", () => {
  watched();
  vi.advanceTimersByTime(4_999);
  window.dispatchEvent(new Event("pointermove"));
  expect(window.localStorage.getItem(key)).toBe(String(now));
  vi.advanceTimersByTime(1);
  window.dispatchEvent(new Event("pointermove"));
  expect(window.localStorage.getItem(key)).toBe(String(now + 5_000));
});

test("input in another tab keeps the session too", () => {
  const { activity, onIdle } = watched();
  vi.advanceTimersByTime(idleLimit - 1_000);
  window.localStorage.setItem(key, String(Date.now()));
  window.dispatchEvent(new StorageEvent("storage", { key }));
  expect(activity.getSnapshot()).toBeUndefined();
  vi.advanceTimersByTime(idleLimit - 1);
  expect(onIdle).not.toHaveBeenCalled();
});

test.each([
  ["nothing was written down", undefined],
  ["the clock was set back", String(now + 3_600_000)],
])("the time starts with the session when %s", (_, value) => {
  if (value !== undefined) {
    window.localStorage.setItem(key, value);
  }
  const activity = new Activity();
  const onIdle = vi.fn();
  activity.onIdle = onIdle;
  onTestFinished(activity.subscribe(vi.fn()));
  vi.advanceTimersByTime(idleLimit - 1);
  expect(onIdle).not.toHaveBeenCalled();
  vi.advanceTimersByTime(1);
  expect(onIdle).toHaveBeenCalledTimes(1);
});

test("stops with the session", () => {
  const { activity, onIdle, leave } = watched();
  vi.advanceTimersByTime(idleLimit - 1_000);
  leave();
  expect(activity.getSnapshot()).toBeUndefined();
  vi.advanceTimersByTime(idleLimit);
  window.dispatchEvent(new Event("keydown"));
  expect(onIdle).not.toHaveBeenCalled();
  expect(window.localStorage.getItem(key)).toBe(String(now));
});

test.each([
  ["nothing was written down", undefined, false],
  ["the input is recent", now - idleLimit + 1, false],
  ["the input is as old as the limit", now - idleLimit, true],
  ["the clock was set back", now + 3_600_000, false],
  ["what is written is no time", "soon", false],
])("expired when %s", (_, value, want) => {
  if (value !== undefined) {
    window.localStorage.setItem(key, String(value));
  }
  expect(new Activity().expired()).toBe(want);
});

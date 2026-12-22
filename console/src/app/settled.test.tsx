// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, renderHook } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import { useSettled } from "./settled";

test("a value settles once it stays as it is for the wait, and the first one at once", () => {
  vi.useFakeTimers();
  const { result, rerender } = renderHook(({ value }) => useSettled(value, 1_000), {
    initialProps: { value: "a" },
  });
  expect(result.current).toBe("a");
  rerender({ value: "ab" });
  act(() => {
    vi.advanceTimersByTime(900);
  });
  rerender({ value: "abc" });
  act(() => {
    vi.advanceTimersByTime(900);
  });
  expect(result.current).toBe("a");
  act(() => {
    vi.advanceTimersByTime(100);
  });
  expect(result.current).toBe("abc");
});

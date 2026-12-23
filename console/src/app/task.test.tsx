// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, render, screen } from "@testing-library/react";
import { expect, test } from "vitest";
import { useTask } from "./task";

/** How the test ends a work: well, or with an error. */
type End = (error?: Error) => void;

/** Shows a task whose works end when the test says so. */
function Shown({ works }: { works: End[] }) {
  const { run, busy, error } = useTask(async (name: string) => {
    await new Promise<void>((resolve, reject) => {
      works.push((failure) => {
        if (failure === undefined) {
          resolve();
        } else {
          reject(failure);
        }
      });
    });
    document.title = name;
  });
  return (
    <button
      type="button"
      onClick={() => {
        run("done");
      }}
    >
      {busy ? "busy" : (error?.message ?? "idle")}
    </button>
  );
}

test("a task runs once at a time and tells why it failed until it runs again", async () => {
  const works: End[] = [];
  render(<Shown works={works} />);
  const button = screen.getByRole("button");
  act(() => {
    button.click();
  });
  expect(button.textContent).toBe("busy");
  act(() => {
    button.click();
  });
  expect(works).toHaveLength(1);
  await act(async () => {
    works[0]?.(new Error("broken"));
    await Promise.resolve();
  });
  expect(button.textContent).toBe("broken");
  act(() => {
    button.click();
  });
  expect(button.textContent).toBe("busy");
  await act(async () => {
    works[1]?.();
    await Promise.resolve();
  });
  expect(button.textContent).toBe("idle");
  expect(document.title).toBe("done");
});

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test, vi } from "vitest";
import { Store } from "./store";

class Counter extends Store<number> {
  readonly works: string[] = [];

  constructor() {
    super(0);
  }

  add(): void {
    this.publish(this.getSnapshot() + 1);
  }

  protected override started(): void {
    this.works.push("started");
  }

  protected override stopped(): void {
    this.works.push("stopped");
  }
}

test("tells every subscriber of a change until it leaves", () => {
  const counter = new Counter();
  const [first, second] = [vi.fn(), vi.fn()];
  const leave = counter.subscribe(first);
  counter.subscribe(second);
  counter.add();
  leave();
  counter.add();
  expect(counter.getSnapshot()).toBe(2);
  expect(first).toHaveBeenCalledTimes(1);
  expect(second).toHaveBeenCalledTimes(2);
});

test("works from the first subscriber to the last", () => {
  const counter = new Counter();
  const leave = [counter.subscribe(vi.fn()), counter.subscribe(vi.fn())];
  expect(counter.works).toEqual(["started"]);
  leave[0]?.();
  leave[0]?.();
  expect(counter.works).toEqual(["started"]);
  leave[1]?.();
  expect(counter.works).toEqual(["started", "stopped"]);
  counter.subscribe(vi.fn());
  expect(counter.works).toEqual(["started", "stopped", "started"]);
});

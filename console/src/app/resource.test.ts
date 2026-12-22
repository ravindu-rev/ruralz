// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, onTestFinished, test, vi } from "vitest";
import { ProblemError, UnreachableError } from "../api/errors";
import { now, setHidden, settled } from "../test/browser";
import { Resource, maxBackoff, retryAfterFailure, settleAfter, settleLimit } from "./resource";

const gone = new UnreachableError("gone");

function problem(status: number, retryAfter?: number): ProblemError {
  return new ProblemError(
    { title: "x", status, code: "RZ-CP-004", requestId: "r", detail: "x" },
    retryAfter,
  );
}

/** Returns a resource that answers with the next of some values, throwing the errors in them. */
function resource(values: readonly unknown[], every?: number) {
  const left = [...values];
  const load = vi.fn<(signal: AbortSignal) => Promise<unknown>>(() => {
    const value = left.length > 1 ? left.shift() : left[0];
    return value instanceof Error ? Promise.reject(value) : Promise.resolve(value);
  });
  return { load, live: new Resource(load, every) };
}

/** Shows a resource until the test ends or the function it returns is called. */
function show(live: Resource<unknown>, listener: () => void = vi.fn()): () => void {
  const leave = live.subscribe(listener);
  onTestFinished(leave);
  return leave;
}

beforeEach(() => {
  vi.useFakeTimers({ now });
});

describe("a resource", () => {
  test("reads with its first subscriber", async () => {
    const { live, load } = resource(["one"]);
    expect(live.getSnapshot()).toEqual({
      data: undefined,
      error: undefined,
      busy: true,
      at: undefined,
    });
    expect(load).not.toHaveBeenCalled();
    show(live);
    await settled();
    expect(live.getSnapshot()).toEqual({ data: "one", error: undefined, busy: false, at: now });
  });

  test("reads once when it is not polled", async () => {
    const { live, load } = resource(["one"]);
    show(live);
    await vi.advanceTimersByTimeAsync(3_600_000);
    expect(load).toHaveBeenCalledTimes(1);
  });

  test("reads again every so often when it is", async () => {
    const { live, load } = resource(["one", "two"], 10_000);
    show(live);
    await vi.advanceTimersByTimeAsync(9_999);
    expect(load).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(load).toHaveBeenCalledTimes(2);
    expect(live.getSnapshot()).toMatchObject({ data: "two", at: now + 10_000 });
  });

  test("keeps the answer it has while another is read", async () => {
    const { live } = resource(["one", "two"]);
    show(live);
    await settled();
    live.refresh();
    expect(live.getSnapshot()).toMatchObject({ data: "one", busy: true });
    await settled();
    expect(live.getSnapshot()).toMatchObject({ data: "two", busy: false });
  });

  test("cancels its request and its timer with the last subscriber", async () => {
    const { live, load } = resource(["one"], 10_000);
    const leave = show(live);
    const [signal] = load.mock.calls[0] ?? [];
    leave();
    expect(signal?.aborted).toBe(true);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(load).toHaveBeenCalledTimes(1);
    expect(live.getSnapshot().data).toBeUndefined();
  });

  test("is not read again for nobody, as after a write that ends once its screen is gone", async () => {
    const { live, load } = resource(["one"], 10_000);
    const leave = show(live);
    await settled();
    leave();
    live.settle();
    live.refresh();
    await vi.advanceTimersByTimeAsync(60_000);
    expect(load).toHaveBeenCalledTimes(1);
  });

  test("drops what an older request answers", async () => {
    const answers: ((value: string) => void)[] = [];
    const live = new Resource(() => new Promise<string>((resolve) => answers.push(resolve)));
    show(live);
    live.refresh();
    answers[1]?.("new");
    await settled();
    answers[0]?.("old");
    await settled();
    expect(live.getSnapshot().data).toBe("new");
  });
});

describe("a failure", () => {
  test("that may pass is tried again with a wait that doubles up to a minute", async () => {
    const { live, load } = resource([gone], 10_000);
    show(live);
    await settled();
    for (const wait of [2_000, 4_000, 8_000, 16_000, 32_000, maxBackoff, maxBackoff]) {
      const calls = load.mock.calls.length;
      await vi.advanceTimersByTimeAsync(wait - 1);
      expect(load).toHaveBeenCalledTimes(calls);
      await vi.advanceTimersByTimeAsync(1);
      expect(load).toHaveBeenCalledTimes(calls + 1);
    }
  });

  test("keeps the last answer and its time", async () => {
    const { live } = resource(["one", gone]);
    show(live);
    await settled();
    await vi.advanceTimersByTimeAsync(5_000);
    live.refresh();
    await settled();
    expect(live.getSnapshot()).toEqual({ data: "one", error: gone, busy: false, at: now });
  });

  test("waits as long as the server asks", async () => {
    const { live, load } = resource([problem(503, 30_000), "one"]);
    show(live);
    await vi.advanceTimersByTimeAsync(29_999);
    expect(load).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(live.getSnapshot()).toMatchObject({ data: "one", error: undefined });
  });

  test("is forgotten by an answer", async () => {
    const { live, load } = resource([gone, gone, "one", gone, "two"], 10_000);
    show(live);
    await vi.advanceTimersByTimeAsync(2_000 + 4_000 + 10_000);
    expect(load).toHaveBeenCalledTimes(4);
    await vi.advanceTimersByTimeAsync(retryAfterFailure);
    expect(live.getSnapshot()).toMatchObject({ data: "two", error: undefined });
  });

  test("that stays is not tried again", async () => {
    const { live, load } = resource([problem(403)], 10_000);
    show(live);
    await vi.advanceTimersByTimeAsync(3_600_000);
    expect(load).toHaveBeenCalledTimes(1);
    expect(live.getSnapshot().error).toMatchObject({ status: 403 });
  });
});

describe("a hidden tab", () => {
  test("sends nothing, and catches up once it is shown", async () => {
    const { live, load } = resource(["one"], 10_000);
    show(live);
    await settled();
    setHidden(true);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(load).toHaveBeenCalledTimes(1);
    setHidden(false);
    await settled();
    expect(load).toHaveBeenCalledTimes(2);
  });

  test("shown before the next read is due keeps the time of it", async () => {
    const { live, load } = resource(["one"], 10_000);
    show(live);
    await settled();
    setHidden(true);
    await vi.advanceTimersByTimeAsync(4_000);
    setHidden(false);
    await vi.advanceTimersByTimeAsync(5_999);
    expect(load).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(load).toHaveBeenCalledTimes(2);
  });
});

describe("after a write, settle", () => {
  test("reads now and once more, for a replica that trails", async () => {
    const { live, load } = resource(["before", "before", "after"]);
    show(live);
    await settled();
    live.settle();
    await settled();
    expect(live.getSnapshot().data).toBe("before");
    await vi.advanceTimersByTimeAsync(settleAfter);
    expect(live.getSnapshot().data).toBe("after");
    await vi.advanceTimersByTimeAsync(3_600_000);
    expect(load).toHaveBeenCalledTimes(3);
  });

  test("does not show a failure that passes, as of a change of the leader", async () => {
    const { live } = resource(["before", problem(503), problem(503), "after"]);
    const errors = new Set<unknown>();
    show(live, () => errors.add(live.getSnapshot().error));
    await settled();
    live.settle();
    await vi.advanceTimersByTimeAsync(2 * settleAfter);
    expect(live.getSnapshot()).toMatchObject({ data: "after", busy: false });
    expect([...errors]).toEqual([undefined]);
  });

  test("shows one that lasts", async () => {
    const { live } = resource(["before", problem(503)]);
    show(live);
    await settled();
    live.settle();
    await vi.advanceTimersByTimeAsync(settleLimit - 1);
    expect(live.getSnapshot()).toMatchObject({ error: undefined, busy: true });
    await vi.advanceTimersByTimeAsync(1);
    expect(live.getSnapshot()).toMatchObject({ data: "before", error: { status: 503 } });
  });

  test("shows one that stays at once", async () => {
    const { live } = resource(["before", problem(403)]);
    show(live);
    await settled();
    live.settle();
    await settled();
    expect(live.getSnapshot().error).toMatchObject({ status: 403 });
  });
});

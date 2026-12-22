// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test, vi } from "vitest";
import { UnreachableError } from "../api/errors";
import { Pages, type Page } from "./pages";

const gone = new UnreachableError("gone");

/** Returns a list whose page at a cursor a map holds, and what it asked for. */
function pages(at: Map<string | undefined, Page<number> | Error>) {
  const load = vi.fn<(cursor: string | undefined, signal: AbortSignal) => Promise<Page<number>>>(
    (cursor) => {
      const page = at.get(cursor);
      return page === undefined || page instanceof Error
        ? Promise.reject(page ?? new Error("no such page"))
        : Promise.resolve(page);
    },
  );
  return { load, list: new Pages(load) };
}

const first: Page<number> = { items: [9, 8], next: "8" };
const second: Page<number> = { items: [7], next: undefined };

/** Returns a list of two pages. */
function twoPages() {
  return new Map<string | undefined, Page<number> | Error>([
    [undefined, first],
    ["8", second],
  ]);
}

test("reads the first page, and each next one on request", async () => {
  const { list } = pages(twoPages());
  expect(list.getSnapshot()).toMatchObject({ items: [], busy: true, loaded: false });
  list.subscribe(vi.fn());
  await vi.waitFor(() => {
    expect(list.getSnapshot()).toMatchObject({ ...first, busy: false, loaded: true });
  });
  list.more();
  expect(list.getSnapshot()).toMatchObject({ ...first, busy: true });
  await vi.waitFor(() => {
    expect(list.getSnapshot()).toMatchObject({ items: [9, 8, 7], next: undefined, busy: false });
  });
});

test("keeps the pages before one that failed, and tries that again", async () => {
  const at = new Map<string | undefined, Page<number> | Error>([
    [undefined, first],
    ["8", gone],
  ]);
  const { list } = pages(at);
  list.subscribe(vi.fn());
  await vi.waitFor(() => {
    expect(list.getSnapshot().loaded).toBe(true);
  });
  list.more();
  await vi.waitFor(() => {
    expect(list.getSnapshot()).toMatchObject({ ...first, error: gone, busy: false });
  });
  at.set("8", second);
  list.more();
  await vi.waitFor(() => {
    expect(list.getSnapshot()).toMatchObject({ items: [9, 8, 7], error: undefined });
  });
});

test("tries a first page that failed again", async () => {
  const at = new Map<string | undefined, Page<number> | Error>([[undefined, gone]]);
  const { list } = pages(at);
  list.subscribe(vi.fn());
  await vi.waitFor(() => {
    expect(list.getSnapshot()).toMatchObject({ error: gone, loaded: false, busy: false });
  });
  at.set(undefined, first);
  list.more();
  await vi.waitFor(() => {
    expect(list.getSnapshot()).toMatchObject({ ...first, error: undefined, loaded: true });
  });
});

test("starts over from the first page on a refresh", async () => {
  const at = twoPages();
  const { list } = pages(at);
  list.subscribe(vi.fn());
  await vi.waitFor(() => {
    expect(list.getSnapshot().loaded).toBe(true);
  });
  list.more();
  at.set(undefined, { items: [10, 9], next: "9" });
  list.refresh();
  await vi.waitFor(() => {
    expect(list.getSnapshot()).toMatchObject({ items: [10, 9], next: "9", busy: false });
  });
});

test("cancels its request with the last subscriber", () => {
  const { list, load } = pages(twoPages());
  const leave = list.subscribe(vi.fn());
  leave();
  expect(load.mock.calls[0]?.[1].aborted).toBe(true);
});

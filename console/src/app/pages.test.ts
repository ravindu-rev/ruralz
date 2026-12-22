// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, expect, onTestFinished, test, vi } from "vitest";
import { UnreachableError } from "../api/errors";
import { now, settled } from "../test/browser";
import { global } from "../test/data";
import { FakeServer } from "../test/server";
import { createServices } from "./context";
import { Pages, readAll, type Page } from "./pages";
import { retryAfterFailure } from "./resource";

const gone = new UnreachableError("gone");

/** What a list answers for the page after a cursor. */
type Answers = Map<string | undefined, Page<number> | Error>;

/** Shows a list whose page at a cursor a map holds, until the test ends. */
function pages(at: Answers, every?: number) {
  const load = vi.fn<(cursor: string | undefined, signal: AbortSignal) => Promise<Page<number>>>(
    (cursor) => {
      const page = at.get(cursor);
      return page === undefined || page instanceof Error
        ? Promise.reject(page ?? new Error("no such page"))
        : Promise.resolve(page);
    },
  );
  const list = new Pages(load, every);
  onTestFinished(list.resource.subscribe(vi.fn()));
  return { list, load, cursors: () => load.mock.calls.map(([cursor]) => cursor) };
}

/** Returns the answers of a list of three pages. */
function threePages(): Answers {
  return new Map([
    [undefined, { items: [9, 8], next: "8" }],
    ["8", { items: [7, 6], next: "6" }],
    ["6", { items: [5], next: undefined }],
  ]);
}

const shown = ({ list }: ReturnType<typeof pages>) => list.resource.getSnapshot();

beforeEach(() => {
  vi.useFakeTimers({ now });
});

test("reads the first page, and each next one on request", async () => {
  const read = pages(threePages());
  await settled();
  expect(shown(read)).toMatchObject({ data: { items: [9, 8], next: "8", pages: 1 }, busy: false });
  read.list.more();
  expect(read.list.wanted).toBe(2);
  expect(shown(read)).toMatchObject({ data: { items: [9, 8] }, busy: true });
  await settled();
  expect(shown(read).data).toEqual({ items: [9, 8, 7, 6], next: "6", pages: 2 });
  read.list.more();
  await settled();
  expect(shown(read).data).toEqual({ items: [9, 8, 7, 6, 5], next: undefined, pages: 3 });
  expect(read.cursors()).toEqual([undefined, "8", "6"]);
});

test("a read again covers every page that is shown, at once", async () => {
  const at = threePages();
  const read = pages(at, 10_000);
  await settled();
  read.list.more();
  await settled();
  at.set(undefined, { items: [10, 9], next: "9" });
  at.set("9", { items: [8, 7], next: "7" });
  await vi.advanceTimersByTimeAsync(10_000);
  expect(shown(read).data).toEqual({ items: [10, 9, 8, 7], next: "7", pages: 2 });
  expect(read.cursors()).toEqual([undefined, "8", undefined, "9"]);
});

test("a list that got shorter ends where it ends now", async () => {
  const at = threePages();
  const read = pages(at);
  await settled();
  read.list.more();
  await settled();
  at.set(undefined, { items: [9], next: undefined });
  read.list.resource.refresh();
  await settled();
  expect(shown(read).data).toEqual({ items: [9], next: undefined, pages: 1 });
});

test("keeps the pages before one that failed, and tries that again", async () => {
  const at = threePages();
  at.set("8", gone);
  const read = pages(at);
  await settled();
  read.list.more();
  await settled();
  expect(shown(read)).toMatchObject({ data: { items: [9, 8] }, error: gone, busy: false });
  at.set("8", { items: [7], next: undefined });
  await vi.advanceTimersByTimeAsync(retryAfterFailure);
  expect(shown(read)).toMatchObject({ data: { items: [9, 8, 7] }, error: undefined });
});

test("tries a first page that failed again", async () => {
  const read = pages(new Map([[undefined, gone]]));
  await settled();
  expect(shown(read)).toMatchObject({ data: undefined, error: gone, busy: false });
  read.list.more();
  await settled();
  expect(read.list.wanted).toBe(1);
  expect(read.cursors()).toEqual([undefined, undefined]);
});

test("a change that is read again while the next page is read loses none of both", async () => {
  const read = pages(threePages());
  await settled();
  read.list.more();
  read.list.resource.refresh();
  await settled();
  expect(shown(read).data).toEqual({ items: [9, 8, 7, 6], next: "6", pages: 2 });
});

test("readAll reads a list to its end, in the largest pages", async () => {
  const server = new FakeServer().signIn("ann", [global("admin")]);
  server.on("backup.list", ({ query }) => ({
    backups: [],
    ...(query?.cursor === undefined && { next: "b" }),
  }));
  const { client } = createServices({ fetch: server.fetch, cookies: () => server.cookies });
  const read = vi
    .fn<() => readonly string[]>()
    .mockReturnValueOnce(["a", "b"])
    .mockReturnValueOnce(["c"]);
  const all = await readAll(client, "backup.list", {}, read, new AbortController().signal);
  expect(all).toEqual(["a", "b", "c"]);
  expect(server.inputs("backup.list").map(({ query }) => query)).toEqual([
    { limit: "1000" },
    { cursor: "b", limit: "1000" },
  ]);
});

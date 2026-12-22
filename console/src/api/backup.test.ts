// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import { backupParts } from "../test/backup";
import { isWholeBackup } from "./backup";

/** The bytes of a full chunk with its flag and its length. */
const chunk = 5 + (64 << 10) + 16;

/** The bytes before the first chunk of a file that backupParts returns. */
const head = 17 + 4 + 300;

test.each([
  ["of one empty chunk", 0, 0],
  ["of one full chunk", 0, 64 << 10],
  ["of a chunk before a short one", 1, 5],
  ["of a chunk before a full one", 1, 64 << 10],
  ["of many chunks before a short one", 40, 1],
  ["of many chunks before a full one", 40, 64 << 10],
])("a backup %s is whole", async (_, chunks, rest) => {
  expect(await isWholeBackup(new Blob(backupParts(chunks, rest)))).toBe(true);
});

test.each([
  ["that is empty", 0],
  ["cut in its magic line", 9],
  ["cut in the length of its header", 19],
  ["cut in its header", head - 1],
  ["cut before its first chunk", head],
  ["cut in the length of a chunk", head + 2],
  ["cut in a chunk", head + chunk + 100],
  ["cut between two chunks", head + 2 * chunk],
  ["cut in its last chunk", head + 5 * chunk + 10],
  ["cut before its trailer", head + 5 * chunk + 5 + 16 + 100],
  ["cut in its trailer", head + 5 * chunk + 5 + 16 + 100 + 4 + 499],
])("a backup %s is not", async (_, size) => {
  const whole = new Blob(backupParts(5, 100));
  expect(whole.size).toBe(head + 5 * chunk + 5 + 16 + 100 + 4 + 500);
  expect(await isWholeBackup(whole.slice(0, size))).toBe(false);
});

test.each<[string, BlobPart[]]>([
  ["something after its trailer", [...backupParts(1, 1), "\n"]],
  ["another format's first line", ["ruralz.backup.v2\n", ...backupParts(1, 1).slice(1)]],
  ["a page of a proxy in its place", ["<!doctype html><title>Sign in</title>"]],
])("a file with %s is no backup", async (_, parts) => {
  expect(await isWholeBackup(new Blob(parts))).toBe(false);
});

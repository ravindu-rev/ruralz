// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import type { Content, Edit } from "../../app/drafts";
import { comparePaths, editState } from "./bundle";
import {
  bytesOf,
  changed,
  contentOf,
  decoded,
  editableText,
  editedFiles,
  encoded,
  endingOf,
  fromField,
  maxEdit,
  pathRefusal,
  same,
  toField,
} from "./content";

const text = (value: string): Content => ({ text: value });
const at = { commit: "c1", path: "a" };

describe("the content of a file", () => {
  test("is its text, or its bytes where they are none", () => {
    expect(contentOf({ ...at, text: "" })).toEqual({ text: "" });
    expect(contentOf({ ...at, base64: "/w==" })).toEqual({ base64: "/w==" });
    expect(contentOf(at)).toEqual({ base64: "" });
  });

  test.each<[string, number[], Content]>([
    ["text", [0x61, 0xc3, 0xa4], { text: "aä" }],
    ["text with a byte order mark", [0xef, 0xbb, 0xbf, 0x61], { text: "\ufeffa" }],
    ["bytes that are no UTF-8", [0xff, 0x00, 0x61], { base64: "/wBh" }],
  ])("of %s is read and written as it is", (_, bytes, content) => {
    expect(decoded(Uint8Array.from(bytes))).toEqual(content);
    expect([...encoded(content)]).toEqual(bytes);
    expect(bytesOf(content)).toBe(bytes.length);
  });

  test("of many bytes is encoded piece by piece", () => {
    const bytes = new Uint8Array(100_001).fill(0xff);
    const content = decoded(bytes);
    expect(bytesOf(content)).toBe(100_001);
    expect(encoded(content)).toEqual(bytes);
  });

  test("can be edited as text unless it holds a NUL or is larger than an edit", () => {
    expect(editableText(text("a"))).toBe("a");
    expect(editableText(text("a\0"))).toBeUndefined();
    expect(editableText(text("a".repeat(maxEdit + 1)))).toBeUndefined();
    expect(editableText({ base64: "/w==" })).toBeUndefined();
  });

  test.each<[string, Content | undefined, Content | undefined, boolean]>([
    ["two missing files", undefined, undefined, true],
    ["a missing file and an empty one", undefined, text(""), false],
    ["equal texts", text("a"), text("a"), true],
    ["other texts", text("a"), text("b"), false],
    ["equal bytes", { base64: "/w==" }, { base64: "/w==" }, true],
    ["a text and bytes", text("/w=="), { base64: "/w==" }, false],
  ])("is compared: %s", (_, one, other, want) => {
    expect(same(one, other)).toBe(want);
    expect(same(other, one)).toBe(want);
  });
});

describe("an edit", () => {
  test("is sent as new content or a deletion, in the order of the paths", () => {
    const edits = new Map<string, Edit>([
      ["b", { was: text("b"), is: undefined }],
      ["a", { was: undefined, is: text("a") }],
      ["c", { was: text("c"), is: { base64: "/w==" } }],
    ]);
    expect(editedFiles(edits)).toEqual([
      { path: "a", text: "a" },
      { path: "b", delete: true },
      { path: "c", base64: "/w==" },
    ]);
  });

  test("of a file that is again as it was is none", () => {
    const once = changed(new Map(), "a", text("1"), text("2"));
    expect(once.size).toBe(1);
    expect(changed(once, "a", text("1"), text("1")).size).toBe(0);
  });

  test("stays contested until the user chose", () => {
    const edits = new Map<string, Edit>([
      ["a", { was: text("1"), is: text("2"), contested: true }],
    ]);
    expect(changed(edits, "a", text("1"), text("3")).get("a")?.contested).toBe(true);
  });

  test.each<[string, Edit | undefined, string | undefined]>([
    ["no edit", undefined, undefined],
    ["an added file", { was: undefined, is: text("a") }, "Added"],
    ["a deleted file", { was: text("a"), is: undefined }, "Deleted"],
    ["an edited file", { was: text("a"), is: text("b") }, "Edited"],
    [
      "one the branch changed too",
      { was: text("a"), is: text("b"), contested: true },
      "Changed on the branch too",
    ],
  ])("is named: %s", (_, edit, want) => {
    expect(editState(edit)?.text).toBe(want);
  });
});

test.each([
  ["", "Enter a path, such as routes/orders.yaml."],
  ["a\\b", "A path holds no backslash and no control character."],
  ["a\nb", "A path holds no backslash and no control character."],
  ["/a", "Enter it from the Bundle's directory on, such as routes/orders.yaml."],
  ["a/", "Enter it from the Bundle's directory on, such as routes/orders.yaml."],
  ["a//b", "Enter it from the Bundle's directory on, such as routes/orders.yaml."],
  ["./a", "Enter it from the Bundle's directory on, such as routes/orders.yaml."],
  ["../a", "Enter it from the Bundle's directory on, such as routes/orders.yaml."],
  ["a/.GIT/b", "Git keeps .git to itself."],
  ["overlays/prod/routes.yaml", undefined],
  [".ruralzignore", undefined],
])("the path %j is refused as %j", (path, want) => {
  expect(pathRefusal(path)).toBe(want);
});

test.each<[string, "\n" | "\r\n" | undefined, string]>([
  ["", "\n", ""],
  ["a\nb\n", "\n", "a\nb\n"],
  ["a\r\nb\r\n", "\r\n", "a\nb\n"],
  ["a\r\nb\n", undefined, "a\nb\n"],
  ["a\rb", undefined, "a\nb"],
])("the lines of %j end with %j", (value, ending, field) => {
  expect(endingOf(value)).toBe(ending);
  expect(toField(value)).toBe(field);
  if (ending !== undefined) {
    expect(fromField(field, value)).toBe(value);
  }
});

test("the files of a directory stay together, before a file whose name goes on", () => {
  expect(["a.yaml", "b/c", "a/z", "a/b/c", "a/b"].sort(comparePaths)).toEqual([
    "a/b",
    "a/b/c",
    "a/z",
    "a.yaml",
    "b/c",
  ]);
});

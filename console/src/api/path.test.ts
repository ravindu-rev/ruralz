// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import { hiddenIn, pathText, printable, printableLines, valueText } from "./path";

test.each<[string, readonly unknown[], string]>([
  ["fields", ["spec", "timeout"], "spec.timeout"],
  ["a field in quotes", ["metadata", "labels", "a.b/c"], 'metadata.labels["a.b/c"]'],
  ["a keyed entry", ["spec", "policies", { name: "waf" }], "spec.policies[name=waf]"],
  ["a keyed entry in quotes", ["spec", { name: "a b" }], 'spec[name="a b"]'],
  ["an element of a set", ["capabilities", { item: "log.write" }], "capabilities[item=log.write]"],
  ["an element that is an object", ["set", { item: { a: 1 } }], 'set[item={"a":1}]'],
  ["a position", ["spec", "listeners", 0, "port"], "spec.listeners[0].port"],
  ["a member that cannot be seen", ["spec", "a\u202eb"], 'spec["a\\u202eb"]'],
  ["nothing", [], ""],
])("the path of %s", (_, path, want) => {
  expect(pathText(path)).toBe(want);
});

test.each<[string, unknown, string]>([
  ["a word", "http://orders:8080", "http://orders:8080"],
  ["a duration", "5s", "5s"],
  ["a text", "a b", '"a b"'],
  ["an empty text", "", '""'],
  ["a text that reads as a number", "1.4", '"1.4"'],
  ["a text that reads as a boolean", "true", '"true"'],
  ["a text that reads as nothing", "null", '"null"'],
  ["a number", 1.5, "1.5"],
  ["a boolean", false, "false"],
  ["a list", ["a", 1], '["a",1]'],
  ["an object", { name: "waf" }, '{"name":"waf"}'],
  ["nothing", undefined, "null"],
])("the value of %s", (_, value, want) => {
  expect(valueText(value)).toBe(want);
});

test.each([
  ["what is printed", "naïve 日本 a-b", "naïve 日本 a-b"],
  ["a line break", "a\nb", "a\\u000ab"],
  ["a bidirectional override", "a\u202eb", "a\\u202eb"],
  ["a space of no width", "a\u200bb", "a\\u200bb"],
  ["a space that does not break", "a\u00a0b", "a\\u00a0b"],
  ["a line separator", "a\u2028b", "a\\u2028b"],
  ["a character of the higher planes", "a\u{e0041}b", "a\\U000e0041b"],
])("printable keeps or names %s", (_, text, want) => {
  expect(printable(text)).toBe(want);
});

test("printableLines keeps the lines and shows a tab as spaces", () => {
  expect(printableLines("a:\n\tb\u202e\n")).toEqual(["a:", "    b\\u202e", ""]);
});

test.each<[string, string, ReturnType<typeof hiddenIn>]>([
  ["none", "a:\t1\r\nb: 2\n", undefined],
  ["the first of several", "a: 1\r\nb: \u200b\u202e", { line: 2, code: "\\u200b" }],
  ["a space that is not the usual one", "a:\u00a01", { line: 1, code: "\\u00a0" }],
  ["a byte order mark", "\ufeffa: 1", { line: 1, code: "\\ufeff" }],
])("a text hides %s", (_, text, want) => {
  expect(hiddenIn(text)).toEqual(want);
});

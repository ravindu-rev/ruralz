// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import sheet from "./console.css?raw";
import tokens from "./tokens.css?raw";

/** Returns the tokens that a part of the token sheet sets. */
function read(part: string): Map<string, string> {
  return new Map(
    [...part.matchAll(/--([a-z-]+):\s*([^;]+);/g)].map(([, name = "", value = ""]) => [
      name,
      value.trim(),
    ]),
  );
}

const [first = "", second = ""] = tokens.split("@media (prefers-color-scheme: dark)");
const light = read(first);
const dark = new Map([...light, ...read(second)]);
const isColor = (value: string) => /^(#|rgb)/.test(value);

/** Returns the relative luminance of a color, #rrggbb, as WCAG 2.2 defines it. */
function luminance(color: string): number {
  const [red = 0, green = 0, blue = 0] = [1, 3, 5].map((at) => {
    const channel = Number.parseInt(color.slice(at, at + 2), 16) / 255;
    return channel <= 0.04045 ? channel / 12.92 : ((channel + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * red + 0.7152 * green + 0.0722 * blue;
}

/** Returns the contrast ratio of two tokens in a theme. */
function contrast(theme: ReadonlyMap<string, string>, one: string, other: string): number {
  const [low = 0, high = 0] = [one, other]
    .map((name) => luminance(theme.get(name) ?? ""))
    .sort((a, b) => a - b);
  return (high + 0.05) / (low + 0.05);
}

const grounds = ["page", "surface", "raised"];
const states = ["ok", "warn", "bad", "info"];
const messages = states.map((state) => `${state}-back`);

/** Text and what it stands on, which needs 4.5 to 1. */
const texts: readonly [string, readonly string[]][] = [
  ["text", [...grounds, ...messages]],
  ["muted", grounds],
  ["accent", [...grounds, ...messages]],
  ["accent-strong", [...grounds, ...messages]],
  ["on-accent", ["accent", "accent-strong"]],
  ...states.map((state): [string, readonly string[]] => [state, [...grounds, `${state}-back`]]),
];

/** The edge of a control and the focus ring, which need 3 to 1. */
const edges: readonly [string, readonly string[]][] = [
  ["edge", grounds],
  ["accent", [...grounds, ...messages]],
];

describe.each([
  ["light", light],
  ["dark", dark],
])("the %s theme", (_, theme) => {
  test.each(texts)("%s can be read on %j", (text, backs) => {
    for (const back of backs) {
      expect(contrast(theme, text, back), back).toBeGreaterThanOrEqual(4.5);
    }
  });

  test.each(edges)("%s can be seen on %j", (edge, backs) => {
    for (const back of backs) {
      expect(contrast(theme, edge, back), back).toBeGreaterThanOrEqual(3);
    }
  });
});

test("contrast is what WCAG 2.2 says", () => {
  const theme = new Map([
    ["black", "#000000"],
    ["white", "#ffffff"],
    ["gray", "#767676"],
  ]);
  expect(contrast(theme, "black", "white")).toBeCloseTo(21);
  expect(contrast(theme, "gray", "white")).toBeCloseTo(4.54, 2);
});

test("every color has a dark counterpart", () => {
  const names = [...light].filter(([, value]) => isColor(value)).map(([name]) => name);
  expect(names).toContain("page");
  expect([...read(second).keys()].sort()).toEqual(names.sort());
});

test("the sheet takes its colors from the tokens, and each token it takes exists", () => {
  const used = new Set([...sheet.matchAll(/var\(--([a-z-]+)\)/g)].map(([, name = ""]) => name));
  expect([...used].filter((name) => !light.has(name))).toEqual([]);
  expect(sheet).not.toMatch(/#[0-9a-f]{3,8}\b|rgb|hsl/i);
});

test("the sheets load nothing", () => {
  expect(tokens + sheet).not.toMatch(/url\(|@import|@font-face/);
});

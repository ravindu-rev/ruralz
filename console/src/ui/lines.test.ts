// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import { diffLines, hunksOf, type Line } from "./lines";

/** Writes lines as a patch does, "-a" for a removed one. */
function patch(lines: readonly Line[]): string {
  const signs = { same: " ", removed: "-", added: "+" };
  return lines.map(({ kind, text }) => signs[kind] + text).join("\n");
}

const lines = (text: string) => (text === "" ? [] : text.split(""));

describe("diffLines", () => {
  test.each([
    ["the same text", "abc", "abc", " a\n b\n c"],
    ["nothing on both sides", "", "", ""],
    ["a new text", "", "ab", "+a\n+b"],
    ["a text that is gone", "ab", "", "-a\n-b"],
    ["a line in the middle", "abc", "axc", " a\n-b\n+x\n c"],
    ["a line put in", "ac", "abc", " a\n+b\n c"],
    ["a line taken out", "abc", "ac", " a\n-b\n c"],
    ["the first and the last line", "abc", "xby", "-a\n+x\n b\n-c\n+y"],
    ["lines that are there twice", "aabb", "abab", " a\n-a\n b\n+a\n b"],
  ])("shows %s", (_, before, after, want) => {
    expect(patch(diffLines(lines(before), lines(after)))).toBe(want);
  });

  test("numbers the lines of each side", () => {
    expect(diffLines(["a", "b"], ["x", "b"]).map(({ before, after }) => [before, after])).toEqual([
      [1, undefined],
      [undefined, 1],
      [2, 2],
    ]);
  });

  test("gives both texts back, with as few changes as there are, whatever they hold", () => {
    // A linear congruential generator, so the texts are the same on every run.
    let seed = 7;
    const next = (below: number) => {
      seed = (seed * 1_103_515_245 + 12_345) % 2_147_483_648;
      return Math.floor((seed / 2_147_483_648) * below);
    };
    const words = () => Array.from({ length: next(12) }, () => "abc".charAt(next(3)));
    for (let round = 0; round < 300; round += 1) {
      const [before, after] = [words(), words()];
      const all = diffLines(before, after);
      expect(all.filter(({ kind }) => kind !== "added").map(({ text }) => text)).toEqual(before);
      expect(all.filter(({ kind }) => kind !== "removed").map(({ text }) => text)).toEqual(after);
      const kept = all.filter(({ kind }) => kind === "same").length;
      expect(kept).toBe(longest(before, after));
    }
  });

  test("finds a few changes in a long text", () => {
    const before = Array.from({ length: 20_000 }, (_, n) => `line ${n}`);
    const after = before.toSpliced(100, 1, "new").toSpliced(19_000, 0, "newer");
    const changed = diffLines(before, after).filter(({ kind }) => kind !== "same");
    expect(changed).toEqual([
      { kind: "removed", text: "line 100", before: 101, after: undefined },
      { kind: "added", text: "new", before: undefined, after: 101 },
      { kind: "added", text: "newer", before: undefined, after: 19_001 },
    ]);
  });

  test("tells texts with too many changes apart as a whole", () => {
    const before = Array.from({ length: 5_000 }, (_, n) => (n === 2_500 ? "kept" : `old ${n}`));
    const after = Array.from({ length: 5_000 }, (_, n) => (n === 2_500 ? "kept" : `new ${n}`));
    const all = diffLines(["same", ...before], ["same", ...after]);
    expect(all.filter(({ kind }) => kind === "same").map(({ text }) => text)).toEqual(["same"]);
    expect(all).toHaveLength(10_001);
  });
});

/** Returns the length of the longest common subsequence of two lists. */
function longest(a: readonly string[], b: readonly string[]): number {
  let row = new Array<number>(b.length + 1).fill(0);
  for (const one of a) {
    const above = row;
    row = [0];
    b.forEach((other, at) => {
      row.push(one === other ? (above[at] ?? 0) + 1 : Math.max(above[at + 1] ?? 0, row[at] ?? 0));
    });
  }
  return row.at(-1) ?? 0;
}

describe("hunksOf", () => {
  const shown = (before: string, after: string, around: number) =>
    hunksOf(diffLines(lines(before), lines(after)), around).map((hunk) =>
      "left" in hunk ? hunk.left : patch(hunk.lines),
    );

  test("leaves out what is far from a change", () => {
    expect(shown("abcdefghij", "abcdEfghij", 1)).toEqual([3, " d\n-e\n+E\n f", 4]);
  });

  test("joins changes that are close", () => {
    expect(shown("abcdef", "AbcDef", 1)).toEqual(["-a\n+A\n b\n c\n-d\n+D\n e", 1]);
  });

  test("leaves everything out of a text that did not change", () => {
    expect(shown("abc", "abc", 3)).toEqual([3]);
  });
});

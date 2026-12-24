// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import { checkWords, encodeQR, type Matrix } from "./qr";

/** A module as "1" for dark and "0" for light. */
function bit(matrix: Matrix, x: number, y: number): string {
  return matrix.dark(x, y) ? "1" : "0";
}

/** The format strings of level M with the masks 0 to 7, the highest bit first (ISO/IEC 18004). */
const formats = [
  "101010000010010",
  "101000100100101",
  "101111001111100",
  "101101101001011",
  "100010111111001",
  "100000011001110",
  "100111110010111",
  "100101010100000",
];

/** The version strings of versions 7 to 10, the highest bit first. */
const versionStrings = [
  "000111110010010100",
  "001000010110111100",
  "001001101010011001",
  "001010010011010011",
];

const masks: readonly ((row: number, column: number) => boolean)[] = [
  (i, j) => (i + j) % 2 === 0,
  (i) => i % 2 === 0,
  (_, j) => j % 3 === 0,
  (i, j) => (i + j) % 3 === 0,
  (i, j) => (Math.floor(i / 2) + Math.floor(j / 3)) % 2 === 0,
  (i, j) => ((i * j) % 2) + ((i * j) % 3) === 0,
  (i, j) => (((i * j) % 2) + ((i * j) % 3)) % 2 === 0,
  (i, j) => (((i * j) % 3) + ((i + j) % 2)) % 2 === 0,
];

/** Where the alignment patterns of versions 1 to 10 have their centers. */
const alignments = [
  [],
  [6, 18],
  [6, 22],
  [6, 26],
  [6, 30],
  [6, 34],
  [6, 22, 38],
  [6, 24, 42],
  [6, 26, 46],
  [6, 28, 50],
];

/** The blocks of versions 1 to 10 at level M: how many with how many data words, and check words. */
const blocks = [
  { check: 10, data: [16] },
  { check: 16, data: [28] },
  { check: 26, data: [44] },
  { check: 18, data: [32, 32] },
  { check: 24, data: [43, 43] },
  { check: 16, data: [27, 27, 27, 27] },
  { check: 18, data: [31, 31, 31, 31] },
  { check: 22, data: [38, 38, 39, 39] },
  { check: 22, data: [36, 36, 36, 37, 37] },
  { check: 26, data: [43, 43, 43, 43, 44] },
];

/** Reports whether a module holds a pattern, by the drawing of the standard. */
function reserved(version: number, x: number, y: number): boolean {
  const size = 17 + 4 * version;
  const finder = (x < 9 && y < 9) || (x >= size - 8 && y < 9) || (x < 9 && y >= size - 8);
  const versions =
    version >= 7 && ((x < 6 && y >= size - 11) || (y < 6 && x >= size - 11)) && !finder;
  const centers = alignments[version - 1] ?? [];
  const last = centers.at(-1) ?? 0;
  const alignment = centers.some((row) =>
    centers.some(
      (column) =>
        !(row === 6 && (column === 6 || column === last)) &&
        !(row === last && column === 6) &&
        Math.abs(row - y) <= 2 &&
        Math.abs(column - x) <= 2,
    ),
  );
  return finder || versions || alignment || x === 6 || y === 6;
}

/** Reads a QR code of level M as a reader does, apart from how encodeQR draws one. */
function read(matrix: Matrix): string {
  const { size } = matrix;
  const version = (size - 17) / 4;
  const [first, second] = [formatOf(matrix, false), formatOf(matrix, true)];
  expect(first).toBe(second);
  const mask = masks[formats.indexOf(first)];
  if (mask === undefined) {
    throw new Error(`no format of level M is ${first}`);
  }
  let bits = "";
  for (let right = size - 1, up = true; right > 0; right -= 2, up = !up) {
    if (right === 6) {
      right = 5;
    }
    for (let step = 0; step < size; step++) {
      const y = up ? size - 1 - step : step;
      for (const x of [right, right - 1]) {
        if (!reserved(version, x, y)) {
          bits += matrix.dark(x, y) === mask(y, x) ? "0" : "1";
        }
      }
    }
  }
  const words = (bits.match(/.{8}/g) ?? []).map((word) => Number.parseInt(word, 2));
  const { check, data } = blocks[version - 1] ?? { check: 0, data: [] };
  const parts = data.map((length) => ({ length, words: [] as number[] }));
  for (let at = 0; at < Math.max(...data); at++) {
    for (const part of parts) {
      if (at < part.length) {
        part.words.push(words.shift() ?? 0);
      }
    }
  }
  const checks = parts.map((): number[] => []);
  for (let at = 0; at < check; at++) {
    for (const list of checks) {
      list.push(words.shift() ?? 0);
    }
  }
  for (const [index, part] of parts.entries()) {
    expect(checks[index]).toEqual(checkWords(part.words, check));
  }
  const text = parts
    .flatMap((part) => part.words)
    .map((word) => word.toString(2).padStart(8, "0"))
    .join("");
  expect(text.slice(0, 4)).toBe("0100");
  const start = version < 10 ? 12 : 20;
  const length = Number.parseInt(text.slice(4, start), 2);
  const bytes = Array.from({ length }, (_, at) =>
    Number.parseInt(text.slice(start + 8 * at, start + 8 * at + 8), 2),
  );
  return new TextDecoder().decode(Uint8Array.from(bytes));
}

/** Reads one of the two copies of the format, the highest bit first. */
function formatOf(matrix: Matrix, second: boolean): string {
  const { size } = matrix;
  const places: [number, number][] = [];
  for (let i = 0; i < 15; i++) {
    if (second) {
      places.push(i < 7 ? [8, size - 1 - i] : [size - 15 + i, 8]);
    } else if (i < 8) {
      places.push([i < 6 ? i : i + 1, 8]);
    } else {
      places.push([8, i === 8 ? 7 : 14 - i]);
    }
  }
  return places.map(([x, y]) => bit(matrix, x, y)).join("");
}

function encoded(text: string): Matrix {
  const matrix = encodeQR(text);
  if (matrix === undefined) {
    throw new Error("the text does not fit");
  }
  return matrix;
}

test("the check words are those of the standard's example", () => {
  const data = [32, 91, 11, 120, 209, 114, 220, 77, 67, 64, 236, 17, 236, 17, 236, 17];
  expect(checkWords(data, 10)).toEqual([196, 35, 39, 119, 235, 215, 231, 226, 93, 23]);
});

describe("a reader finds", () => {
  // The most bytes that versions 1 to 10 hold at level M.
  const capacities = [14, 26, 42, 62, 84, 106, 122, 152, 180, 213];

  test.each(capacities.map((bytes, index) => [index + 1, bytes]))(
    "version %i with %i bytes",
    (version, bytes) => {
      const text = "otpauth://totp/Ruralz%20Control:ann?secret=".repeat(6).slice(0, bytes);
      const matrix = encoded(text);
      expect(matrix.size).toBe(17 + 4 * version);
      expect(read(matrix)).toBe(text);
    },
  );

  test("the next version for a byte more", () => {
    expect(encoded("x".repeat(15)).size).toBe(25);
    expect(encoded("x".repeat(181)).size).toBe(57);
  });

  test("a text that is not ASCII", () => {
    expect(read(encoded("Zoë €"))).toBe("Zoë €");
  });

  test("an empty text", () => {
    expect(read(encoded(""))).toBe("");
  });

  test("the enrollment of the longest user name", () => {
    const uri = `otpauth://totp/Ruralz%20Control:${"n".repeat(64)}?algorithm=SHA1&digits=6&issuer=Ruralz%20Control&period=30&secret=${"A".repeat(32)}`;
    expect(read(encoded(uri))).toBe(uri);
  });
});

test("a text too long for version 10 has no code", () => {
  expect(encodeQR("x".repeat(214))).toBeUndefined();
});

test.each([7, 8, 9, 10])("version %i names itself twice", (version) => {
  const capacity = [122, 152, 180, 213][version - 7] ?? 0;
  const matrix = encoded("x".repeat(capacity));
  const { size } = matrix;
  let [long, wide] = ["", ""];
  for (let i = 17; i >= 0; i--) {
    const [near, far] = [Math.floor(i / 3), size - 11 + (i % 3)];
    long += bit(matrix, near, far);
    wide += bit(matrix, far, near);
  }
  expect([long, wide]).toEqual([versionStrings[version - 7], versionStrings[version - 7]]);
});

test("the patterns a reader looks for are there", () => {
  const matrix = encoded("ruralz");
  const { size } = matrix;
  const finder = ["1111111", "1000001", "1011101", "1011101", "1011101", "1000001", "1111111"];
  for (const [left, top] of [
    [0, 0],
    [size - 7, 0],
    [0, size - 7],
  ] as const) {
    const drawn = finder.map((line, y) =>
      Array.from(line, (_, x) => bit(matrix, left + x, top + y)).join(""),
    );
    expect(drawn).toEqual(finder);
  }
  const timing = Array.from({ length: size - 16 }, (_, i) => bit(matrix, 8 + i, 6)).join("");
  expect(timing).toBe("10101");
  expect(bit(matrix, 8, size - 8)).toBe("1");
});

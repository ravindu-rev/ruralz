// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/**
 * The codewords of versions 1 to 10 at error correction level M: all of them, the check codewords
 * of each block, and the blocks (ISO/IEC 18004). Version 10 holds 213 bytes, more than the TOTP
 * enrollment of the longest user name takes.
 */
const versions = [
  { total: 26, check: 10, blocks: 1 },
  { total: 44, check: 16, blocks: 1 },
  { total: 70, check: 26, blocks: 1 },
  { total: 100, check: 18, blocks: 2 },
  { total: 134, check: 24, blocks: 2 },
  { total: 172, check: 16, blocks: 4 },
  { total: 196, check: 18, blocks: 4 },
  { total: 242, check: 22, blocks: 4 },
  { total: 292, check: 22, blocks: 5 },
  { total: 346, check: 26, blocks: 5 },
] as const;

/** The eight masks, by column and row. */
const masks: readonly ((x: number, y: number) => boolean)[] = [
  (x, y) => (x + y) % 2 === 0,
  (_, y) => y % 2 === 0,
  (x) => x % 3 === 0,
  (x, y) => (x + y) % 3 === 0,
  (x, y) => (Math.floor(x / 3) + Math.floor(y / 2)) % 2 === 0,
  (x, y) => ((x * y) % 2) + ((x * y) % 3) === 0,
  (x, y) => (((x * y) % 2) + ((x * y) % 3)) % 2 === 0,
  (x, y) => (((x + y) % 2) + ((x * y) % 3)) % 2 === 0,
];

/** A square of modules, each dark or light, some of them taken by the code's own patterns. */
export class Matrix {
  readonly size: number;
  readonly #dark: Uint8Array;
  readonly #taken: Uint8Array;

  constructor(size: number, from?: Matrix) {
    this.size = size;
    this.#dark = from === undefined ? new Uint8Array(size * size) : from.#dark.slice();
    this.#taken = from === undefined ? new Uint8Array(size * size) : from.#taken;
  }

  /** Reports whether the module in column x of row y is dark. */
  dark(x: number, y: number): boolean {
    return this.#dark[y * this.size + x] === 1;
  }

  /** Reports whether the module belongs to a pattern rather than to the data. */
  taken(x: number, y: number): boolean {
    return this.#taken[y * this.size + x] === 1;
  }

  /** Sets a module of the data. */
  set(x: number, y: number, dark: boolean): void {
    this.#dark[y * this.size + x] = dark ? 1 : 0;
  }

  /** Sets a module of a pattern. */
  take(x: number, y: number, dark: boolean): void {
    this.set(x, y, dark);
    this.#taken[y * this.size + x] = 1;
  }
}

/** Returns the QR code of a text at error correction level M; undefined for one too long. */
export function encodeQR(text: string): Matrix | undefined {
  const bytes = new TextEncoder().encode(text);
  // The mode before the length and the end after the text take 4 bits each.
  const version = versions.findIndex(
    ({ total, check, blocks }, index) =>
      bytes.length + lengthBytes(index + 1) + 1 <= total - check * blocks,
  );
  const shape = versions[version];
  if (shape === undefined) {
    return undefined;
  }
  const plain = new Matrix(21 + 4 * version);
  drawPatterns(plain, version + 1);
  drawFormat(plain, 0);
  drawData(plain, interleave(dataOf(bytes, version + 1), shape));
  let best: Matrix | undefined;
  let lowest = Infinity;
  for (const [index, mask] of masks.entries()) {
    const masked = new Matrix(plain.size, plain);
    drawFormat(masked, index);
    for (let y = 0; y < masked.size; y++) {
      for (let x = 0; x < masked.size; x++) {
        if (!masked.taken(x, y) && mask(x, y)) {
          masked.set(x, y, !masked.dark(x, y));
        }
      }
    }
    const penalty = penaltyOf(masked);
    if (penalty < lowest) {
      [best, lowest] = [masked, penalty];
    }
  }
  return best;
}

/** Returns how many bytes the length of the text takes in a version. */
function lengthBytes(version: number): number {
  return version < 10 ? 1 : 2;
}

/** Returns the data codewords without their padding: the mode, the length, the bytes, the end. */
function dataOf(bytes: Uint8Array, version: number): number[] {
  const nibbles = [4];
  const length = lengthBytes(version) * 2;
  for (let digit = length - 1; digit >= 0; digit--) {
    nibbles.push((bytes.length >> (digit * 4)) & 15);
  }
  for (const byte of bytes) {
    nibbles.push(byte >> 4, byte & 15);
  }
  nibbles.push(0);
  const words: number[] = [];
  for (let i = 0; i < nibbles.length; i += 2) {
    words.push(((nibbles[i] ?? 0) << 4) | (nibbles[i + 1] ?? 0));
  }
  return words;
}

/** Pads the data, splits it into blocks with their check codewords and interleaves them. */
function interleave(data: number[], shape: (typeof versions)[number]): number[] {
  const { total, check, blocks } = shape;
  const room = total - check * blocks;
  for (let pad = 0xec; data.length < room; pad ^= 0xec ^ 0x11) {
    data.push(pad);
  }
  const short = blocks - (room % blocks);
  const length = Math.floor(room / blocks);
  const parts: number[][] = [];
  for (let index = 0, at = 0; index < blocks; index++) {
    const end = at + length + (index < short ? 0 : 1);
    parts.push(data.slice(at, end));
    at = end;
  }
  const checks = parts.map((part) => checkWords(part, check));
  const words: number[] = [];
  for (const [list, longest] of [
    [parts, length + 1],
    [checks, check],
  ] as const) {
    for (let i = 0; i < longest; i++) {
      for (const part of list) {
        const word = part[i];
        if (word !== undefined) {
          words.push(word);
        }
      }
    }
  }
  return words;
}

/** Multiplies in the field of 256 elements that x^8 + x^4 + x^3 + x^2 + 1 makes. */
function multiply(a: number, b: number): number {
  let product = 0;
  for (let bit = 7; bit >= 0; bit--) {
    product = (product << 1) ^ ((product >> 7) * 0x11d);
    product ^= ((b >> bit) & 1) * a;
  }
  return product;
}

/** Returns the Reed-Solomon check codewords of a block. */
export function checkWords(data: readonly number[], count: number): number[] {
  // The generator, the product of (x - 2^i), without its leading 1.
  let generator = [1];
  for (let i = 0, root = 1; i < count; i++) {
    const next = [...generator, 0];
    for (const [at, factor] of generator.entries()) {
      next[at + 1] = (next[at + 1] ?? 0) ^ multiply(factor, root);
    }
    generator = next;
    root = multiply(root, 2);
  }
  const factors = generator.slice(1);
  let rest = new Array<number>(count).fill(0);
  for (const word of data) {
    const lead = word ^ (rest[0] ?? 0);
    rest = factors.map((factor, at) => (rest[at + 1] ?? 0) ^ multiply(factor, lead));
  }
  return rest;
}

/** Draws the patterns a reader finds the code by, and its version. */
function drawPatterns(matrix: Matrix, version: number): void {
  const { size } = matrix;
  for (let i = 0; i < size; i++) {
    matrix.take(6, i, i % 2 === 0);
    matrix.take(i, 6, i % 2 === 0);
  }
  for (const [left, top] of [
    [0, 0],
    [size - 7, 0],
    [0, size - 7],
  ] as const) {
    for (let y = -1; y <= 7; y++) {
      for (let x = -1; x <= 7; x++) {
        const ring = Math.max(Math.abs(x - 3), Math.abs(y - 3));
        if (within(size, left + x) && within(size, top + y)) {
          matrix.take(left + x, top + y, ring !== 2 && ring !== 4);
        }
      }
    }
  }
  const centers = version === 1 ? [] : version < 7 ? [size - 7] : [6, (size - 1) / 2, size - 7];
  for (const row of centers) {
    for (const column of centers) {
      const onFinder =
        (row === 6 || column === 6) && row !== (size - 1) / 2 && column !== (size - 1) / 2;
      for (let y = -2; y <= 2 && !onFinder; y++) {
        for (let x = -2; x <= 2; x++) {
          matrix.take(column + x, row + y, Math.max(Math.abs(x), Math.abs(y)) !== 1);
        }
      }
    }
  }
  if (version >= 7) {
    const bits = withRemainder(version, 12, 0x1f25);
    for (let i = 0; i < 18; i++) {
      const long = size - 11 + (i % 3);
      const wide = Math.floor(i / 3);
      matrix.take(long, wide, ((bits >> i) & 1) === 1);
      matrix.take(wide, long, ((bits >> i) & 1) === 1);
    }
  }
}

/** Reports whether a column or row is in the code. */
function within(size: number, at: number): boolean {
  return at >= 0 && at < size;
}

/** Appends a BCH code's check bits, as many as the generator has below its leading one. */
function withRemainder(value: number, bits: number, generator: number): number {
  let rest = value;
  for (let i = 0; i < bits; i++) {
    rest = (rest << 1) ^ ((rest >> (bits - 1)) * generator);
  }
  return (value << bits) | rest;
}

/** Draws both copies of the format, level M, whose bits are 00, with a mask. */
function drawFormat(matrix: Matrix, mask: number): void {
  const { size } = matrix;
  const bits = withRemainder(mask, 10, 0x537) ^ 0x5412;
  for (let i = 0; i < 15; i++) {
    const dark = ((bits >> i) & 1) === 1;
    // Around the top left finder pattern, past the timing patterns in row and column 6.
    if (i < 8) {
      matrix.take(8, i < 6 ? i : i + 1, dark);
    } else {
      matrix.take(i === 8 ? 7 : 14 - i, 8, dark);
    }
    // Along the other two.
    if (i < 8) {
      matrix.take(size - 1 - i, 8, dark);
    } else {
      matrix.take(8, size - 15 + i, dark);
    }
  }
  matrix.take(8, size - 8, true);
}

/** Fills the free modules with the codewords, in columns of two that go up and down in turn. */
function drawData(matrix: Matrix, words: readonly number[]): void {
  const { size } = matrix;
  let bit = 0;
  let up = true;
  for (let right = size - 1; right > 0; right -= 2) {
    if (right === 6) {
      right--;
    }
    for (let step = 0; step < size; step++) {
      const y = up ? size - 1 - step : step;
      for (const x of [right, right - 1]) {
        if (!matrix.taken(x, y)) {
          matrix.set(x, y, (((words[bit >> 3] ?? 0) >> (7 - (bit & 7))) & 1) === 1);
          bit++;
        }
      }
    }
    up = !up;
  }
}

/** Scores how hard a masked code is to read, by the four rules of the standard. */
function penaltyOf(matrix: Matrix): number {
  const { size } = matrix;
  let penalty = 0;
  let dark = 0;
  for (const at of [
    (line: number, i: number) => matrix.dark(i, line),
    (line: number, i: number) => matrix.dark(line, i),
  ]) {
    for (let line = 0; line < size; line++) {
      let text = "";
      for (let i = 0; i < size; i++) {
        text += at(line, i) ? "1" : "0";
      }
      for (const [run] of text.matchAll(/0{5,}|1{5,}/g)) {
        penalty += run.length - 2;
      }
      // A finder pattern's 1:1:3:1:1 beside four light modules, the margin's included.
      for (const pattern of [/(?=10111010000)/g, /(?=00001011101)/g]) {
        penalty += 40 * [...`0000${text}0000`.matchAll(pattern)].length;
      }
    }
  }
  for (let y = 0; y < size; y++) {
    for (let x = 0; x < size; x++) {
      const module = matrix.dark(x, y);
      dark += module ? 1 : 0;
      if (
        x + 1 < size &&
        y + 1 < size &&
        module === matrix.dark(x + 1, y) &&
        module === matrix.dark(x, y + 1) &&
        module === matrix.dark(x + 1, y + 1)
      ) {
        penalty += 3;
      }
    }
  }
  const share = dark / (size * size);
  return penalty + 10 * Math.floor(Math.abs(share - 0.5) * 20);
}

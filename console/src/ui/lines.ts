// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/** A line of a text beside another text: in both, only in the old one or only in the new one. */
export interface Line {
  readonly kind: "same" | "removed" | "added";
  readonly text: string;
  /** Its number in the old text, from 1, undefined for an added line. */
  readonly before: number | undefined;
  /** Its number in the new text, from 1, undefined for a removed line. */
  readonly after: number | undefined;
}

/**
 * The most removed and added lines together that are told apart one by one, which bounds the time
 * and the memory it takes. With more of them the old lines are shown removed and the new ones
 * added from the first difference to the last, which is right too, only longer.
 */
const mostChanges = 1_500;

/** Returns the lines of two texts as one sequence with the fewest removed and added ones. */
export function diffLines(before: readonly string[], after: readonly string[]): Line[] {
  let start = 0;
  while (start < before.length && start < after.length && before[start] === after[start]) {
    start += 1;
  }
  let end = 0;
  while (
    end < before.length - start &&
    end < after.length - start &&
    before[before.length - 1 - end] === after[after.length - 1 - end]
  ) {
    end += 1;
  }
  const lines: Line[] = [];
  let [i, j] = [0, 0];
  const add = (kind: Line["kind"]) => {
    const text = (kind === "added" ? after[j] : before[i]) ?? "";
    lines.push({
      kind,
      text,
      before: kind === "added" ? undefined : i + 1,
      after: kind === "removed" ? undefined : j + 1,
    });
    i += kind === "added" ? 0 : 1;
    j += kind === "removed" ? 0 : 1;
  };
  const same = (count: number) => {
    for (let n = 0; n < count; n += 1) {
      add("same");
    }
  };
  same(start);
  const old = before.slice(start, before.length - end);
  const changed = after.slice(start, after.length - end);
  for (const kind of script(old, changed)) {
    add(kind);
  }
  same(end);
  return lines;
}

/** Returns the shortest way from one list of lines to another. */
function script(before: readonly string[], after: readonly string[]): Line["kind"][] {
  const [n, m] = [before.length, after.length];
  const limit = Math.min(n + m, mostChanges);
  // Myers' algorithm: how far into before a path of so many steps reaches on each diagonal, the
  // difference of the two positions. trace keeps it for every number of steps, to walk back.
  const furthest = new Reach(limit);
  const trace: Reach[] = [];
  for (let steps = 0; steps <= limit; steps += 1) {
    trace.push(furthest.copy(steps));
    for (let k = -steps; k <= steps; k += 2) {
      let x = furthest.start(k, steps);
      while (x < n && x - k < m && before[x] === after[x - k]) {
        x += 1;
      }
      furthest.set(k, x);
      if (x >= n && x - k >= m) {
        return walk(trace, n, m);
      }
    }
  }
  return [...before.map((): Line["kind"] => "removed"), ...after.map((): Line["kind"] => "added")];
}

/** How far the paths of some number of steps reach, by diagonal. */
class Reach {
  readonly #at: Int32Array;
  /** Where diagonal 0 stands. */
  readonly #middle: number;

  constructor(steps: number, at = new Int32Array(2 * steps + 3)) {
    this.#at = at;
    this.#middle = steps + 1;
  }

  get(k: number): number {
    return this.#at[this.#middle + k] ?? 0;
  }

  set(k: number, x: number): void {
    this.#at[this.#middle + k] = x;
  }

  /** Returns what paths of that many steps need of it. */
  copy(steps: number): Reach {
    return new Reach(steps, this.#at.slice(this.#middle - steps - 1, this.#middle + steps + 2));
  }

  /** Reports whether the last step onto a diagonal adds a line rather than removing one. */
  adds(k: number, steps: number): boolean {
    return k === -steps || (k !== steps && this.get(k - 1) < this.get(k + 1));
  }

  /** Returns where a path stands after its last step onto a diagonal. */
  start(k: number, steps: number): number {
    return this.adds(k, steps) ? this.get(k + 1) : this.get(k - 1) + 1;
  }
}

/** Walks back from the end along the path that script found. */
function walk(trace: readonly Reach[], n: number, m: number): Line["kind"][] {
  const kinds: Line["kind"][] = [];
  let [x, y] = [n, m];
  for (const [steps, from] of [...trace.entries()].reverse()) {
    const k = x - y;
    const start = steps === 0 ? 0 : from.start(k, steps);
    for (; x > start; x -= 1) {
      kinds.push("same");
    }
    y = x - k;
    if (steps > 0) {
      const adds = from.adds(k, steps);
      kinds.push(adds ? "added" : "removed");
      [x, y] = adds ? [x, y - 1] : [x - 1, y];
    }
  }
  return kinds.reverse();
}

/** A run of lines that are shown, or how many lines without a change are left out. */
export type Hunk = { readonly lines: readonly Line[] } | { readonly left: number };

/** Leaves out the lines that are far from every change, which stay the same. */
export function hunksOf(lines: readonly Line[], around = 3): Hunk[] {
  const near = new Array<boolean>(lines.length).fill(false);
  lines.forEach(({ kind }, at) => {
    if (kind !== "same") {
      near.fill(true, Math.max(0, at - around), at + around + 1);
    }
  });
  const hunks: Hunk[] = [];
  let at = 0;
  while (at < lines.length) {
    const shown = near[at];
    let end = at;
    while (end < lines.length && near[end] === shown) {
      end += 1;
    }
    hunks.push(shown === true ? { lines: lines.slice(at, end) } : { left: end - at });
    at = end;
  }
  return hunks;
}

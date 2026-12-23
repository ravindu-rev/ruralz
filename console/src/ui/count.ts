// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/** Returns a number with its thousands apart, such as "20,000", whatever the browser's language. */
export function numberText(value: number): string {
  return value.toLocaleString("en-US");
}

/** Returns a count with its noun, such as "1 replica" or "2 replicas". */
export function countText(count: number, noun: string, plural = `${noun}s`): string {
  return `${numberText(count)} ${count === 1 ? noun : plural}`;
}

/** Returns a size in the largest unit that leaves at least one of it, such as "1.5 MiB". */
export function sizeText(bytes: number): string {
  let size = bytes;
  let unit = "bytes";
  for (const larger of ["KiB", "MiB", "GiB"]) {
    if (size < 1024) {
      break;
    }
    size /= 1024;
    unit = larger;
  }
  return unit === "bytes" ? countText(bytes, "byte") : `${size.toFixed(size < 10 ? 1 : 0)} ${unit}`;
}

/** Returns a size over a limit, never as the same text as the limit, however close it is. */
export function overText(bytes: number, limit: number): string {
  const text = sizeText(bytes);
  return text === sizeText(limit) ? "slightly more" : text;
}

/** Returns how many of some requests failed, with their share, such as "12 (0.10%)". */
export function shareText(count: number, all: number): string {
  return all === 0
    ? numberText(count)
    : `${numberText(count)} (${((100 * count) / all).toFixed(2)}%)`;
}

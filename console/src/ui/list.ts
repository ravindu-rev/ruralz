// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/** Returns items as a list in a sentence, such as "a, b and c". */
export function listText(items: readonly string[]): string {
  return new Intl.ListFormat("en-GB").format(items);
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/** A Revision's name as people have it at hand: rev- and 12 digits, its digest, or the digits. */
const name = /^(?:rev-)?([0-9a-f]{12})$|^(?:sha256:)?([0-9a-f]{12})[0-9a-f]{52}$/;

/**
 * Returns the digits that the REST API looks a Revision up by, which its display form and its
 * digest begin with, or undefined for a text that names none, or not yet.
 */
export function prefixOf(text: string): string | undefined {
  const [, short, long] = name.exec(text.trim().toLowerCase()) ?? [];
  return short ?? long;
}

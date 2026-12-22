// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { printable } from "../api/path";

/** An identifier that Ruralz Control gives, a ULID. */
const identifier = /\b([0-9A-HJKMNP-TV-Z]{26})\b/;

/** What separates words, which the page shows as one space anyway. */
const space = /[\t\n\r ]+/g;

/**
 * A text of Ruralz Control with the identifiers in it as code, which keeps each on one line. It may
 * hold what a user or a file said, so nothing in it stays invisible.
 */
export function Identified({ text }: { text: string }) {
  // Splitting at a group keeps what it matched, at the odd places.
  return printable(text.replaceAll(space, " "))
    .split(identifier)
    .map((part, index) => (index % 2 === 1 ? <code key={index}>{part}</code> : part));
}

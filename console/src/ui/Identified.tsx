// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/** An identifier that Ruralz Control gives, a ULID. */
const identifier = /\b([0-9A-HJKMNP-TV-Z]{26})\b/;

/** A text of Ruralz Control with the identifiers in it as code, which keeps each on one line. */
export function Identified({ text }: { text: string }) {
  // Splitting at a group keeps what it matched, at the odd places.
  return text
    .split(identifier)
    .map((part, index) => (index % 2 === 1 ? <code key={index}>{part}</code> : part));
}

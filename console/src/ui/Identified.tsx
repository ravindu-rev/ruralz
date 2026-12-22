// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { printable } from "../api/path";
import { commitText, Digest } from "./Digest";
import { ExactTime } from "./Time";

/** A ULID that Ruralz Control gives, a digest, the ID of a Git commit, or a time as it writes one. */
const known =
  /\b([0-9A-HJKMNP-TV-Z]{26}|sha256:[0-9a-f]{64}|[0-9a-f]{64}|[0-9a-f]{40}|[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)?Z)\b/;

/** The ID of a commit, by SHA-1 or SHA-256. */
const commit = /^[0-9a-f]+$/;

/** What separates words, which the page shows as one space anyway. */
const space = /[\t\n\r ]+/g;

/**
 * A text of Ruralz Control with the identifiers in it as code, which keeps each on one line, its
 * digests and commits in their short form and its times in the browser's time zone. It may hold what
 * a user or a file said, so nothing in it stays invisible.
 */
export function Identified({ text }: { text: string }) {
  // Splitting at a group keeps what it matched, at the odd places.
  return printable(text.replaceAll(space, " "))
    .split(known)
    .map((part, index) => {
      if (index % 2 === 0) {
        return part;
      }
      if (part.startsWith("sha256:")) {
        return <Digest key={index} value={part} what="the digest" />;
      }
      if (commit.test(part)) {
        return (
          <code key={index} title={part}>
            {commitText(part)}
          </code>
        );
      }
      return part.includes(":") ? (
        <ExactTime key={index} value={part} />
      ) : (
        <code key={index}>{part}</code>
      );
    });
}

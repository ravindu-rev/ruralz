// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { CopyButton } from "./Copy";

const sha256 = "sha256:";

/** The length of the hexadecimal prefix a digest is shown by. */
const shown = 12;

/** Returns the display form of a Git commit's ID, its first digits, which Git takes too. */
export function commitText(id: string): string {
  return id.slice(0, shown);
}

/** Returns the display form of a Revision's digest, rev-<12 hex>. */
export function revisionText(digest: string): string {
  return digest.startsWith(sha256)
    ? `rev-${digest.slice(sha256.length, sha256.length + shown)}`
    : digest;
}

/** Returns the short form of any other content's digest, sha256:<12 hex>…. */
export function digestText(digest: string): string {
  return digest.startsWith(sha256) && digest.length > sha256.length + shown
    ? `${digest.slice(0, sha256.length + shown)}…`
    : digest;
}

interface DigestProps {
  readonly value: string;
  /** What the digest names, such as "Revision digest". */
  readonly what: string;
  /** Whether it is a Revision's, which is shown as rev-<12 hex>. */
  readonly revision?: boolean;
}

/** A digest in its short form, with the full value to copy. */
export function Digest({ value, what, revision = false }: DigestProps) {
  return (
    <span className="digest">
      <code title={value}>{revision ? revisionText(value) : digestText(value)}</code>
      <CopyButton text={value} what={what} />
    </span>
  );
}

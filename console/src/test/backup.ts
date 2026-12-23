// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/** Returns some bytes after their length, as a backup file holds its parts. */
function part(length: number): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(4 + length).fill(7);
  new DataView(bytes.buffer).setUint32(0, length);
  return bytes;
}

/** The bytes of a full chunk's ciphertext: 64 KiB of the stream and its tag. */
const full = (64 << 10) + 16;

/**
 * Returns the parts of a ruralz.backup.v1 file, whose stream fills some chunks and has a number of
 * bytes left for the last one. Nothing in it opens.
 */
export function backupParts(fullChunks: number, rest: number): BlobPart[] {
  return [
    "ruralz.backup.v1\n",
    part(300),
    ...Array.from({ length: fullChunks }, () => [new Uint8Array([0]), part(full)]).flat(),
    new Uint8Array([1]),
    part(rest + 16),
    part(500),
  ];
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/**
 * The form of a backup file, ruralz.backup.v1, of which every length is 4 bytes, big-endian
 * (docs/architecture/04-control-plane-and-gitops.md "Backup, restore and postgres").
 */

/** What the file begins with. */
const magic = "ruralz.backup.v1\n";

/** The bytes of each chunk but the last: its flag, its length, 64 KiB of the stream and its tag. */
const chunkSize = 1 + 4 + (64 << 10) + 16;

/**
 * Returns whether a file holds a backup from its first byte to its last: the magic line, the
 * header, the chunks up to the one that says it is the last, and the trailer, which ends the file.
 * The answer of a backup that fails on the way breaks off before the trailer, and an HTTP proxy may
 * hide the break from the browser.
 */
export async function isWholeBackup(file: Blob): Promise<boolean> {
  const bytes = async (at: number, length: number): Promise<DataView> =>
    new DataView(await file.slice(at, at + length).arrayBuffer());
  /** Returns where a part ends that its length precedes, which is nowhere without a length. */
  const endOf = async (at: number): Promise<number> => {
    const length = await bytes(at, 4);
    return length.byteLength === 4 ? at + 4 + length.getUint32(0) : Infinity;
  };
  if ((await file.slice(0, magic.length).text()) !== magic) {
    return false;
  }
  let at = await endOf(magic.length);
  // The last chunk and the trailer are shorter than two chunks, so these before them are skipped.
  at += Math.max(0, Math.floor((file.size - at) / chunkSize) - 1) * chunkSize;
  for (let last = false; !last;) {
    const flag = await bytes(at, 1);
    if (flag.byteLength === 0) {
      return false;
    }
    last = flag.getUint8(0) === 1;
    at = await endOf(at + 1);
  }
  return (await endOf(at)) === file.size;
}

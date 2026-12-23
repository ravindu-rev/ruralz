// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { AnchorSet, HeldOnlineKey, Signed, Trust } from "../api/schema.gen";
import { inMinutes } from "./browser";
import { digestOf } from "./fleet";

/** The trust root of every deployment here, as its ID. */
export const rootId = digestOf("9");

/** The server CA's fingerprint. */
export const serverCa = digestOf("8");

/** Returns the public half of an online key that a digit names. */
export function keyOf(digit: string) {
  return { keyId: digestOf(digit), publicKey: btoa(`key ${digit}`) };
}

/** Returns an online key that Ruralz Control holds, some minutes old. */
export function heldKey(
  digit: string,
  state: HeldOnlineKey["state"],
  minutes = -60,
): HeldOnlineKey {
  return { ...keyOf(digit), state, created: inMinutes(minutes), external: false };
}

/** Returns an anchor set in the store epoch of every deployment here, which lists some keys. */
export function anchorSetOf(digits: string, change: Partial<AnchorSet> = {}): AnchorSet {
  return {
    version: "2026-12-10T09:00:00.000000002Z",
    storeEpoch: "2026-12-01T09:00:00.000000001Z",
    onlineKeys: Array.from(digits, keyOf),
    serverCaFingerprint: serverCa,
    ...change,
  };
}

/** Returns what a trust root's Signed object of some content is, whose signature is no real one. */
export function signedOf(content: unknown, keyId = rootId): Signed {
  return { payload: btoa(JSON.stringify(content)), keyId, signature: btoa("signature") };
}

/**
 * Returns the trust of a deployment that signs with key 1, with nothing for the trust root to
 * sign.
 */
export function trustOf(change: Partial<Trust> = {}): Trust {
  const set = anchorSetOf("1");
  return {
    trustRootFingerprint: rootId,
    serverCaFingerprint: serverCa,
    roots: [{ keyId: rootId, publicKey: btoa("root 9") }],
    rootLinks: [],
    storeEpoch: set.storeEpoch,
    anchorSet: set,
    signedAnchorSet: signedOf(set),
    onlineKeys: [heldKey("1", "active")],
    activeKeyId: digestOf("1"),
    nextAnchorSet: {
      storeEpoch: set.storeEpoch,
      onlineKeys: [keyOf("1")],
      serverCaFingerprint: serverCa,
    },
    ...change,
  };
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { AnchorSet, RootLink, Signed, Trust, UnsignedAnchorSet } from "../../api/schema.gen";

/** What the trust root signs for a running deployment. */
export type SignedKind = "anchor-set" | "root-link";

/** What the trust root signed, as its file says before Ruralz Control verifies it. */
export type SignedContent =
  | { readonly kind: "anchor-set"; readonly set: AnchorSet }
  | { readonly kind: "root-link"; readonly link: RootLink; readonly next: string };

/** A file that ruralz trust sign wrote. */
export interface SignedFile {
  readonly signed: Signed;
  readonly content: SignedContent;
}

/** Returns why nothing that a trust root signed can be accepted, where none is pinned. */
export function unpinned({ roots }: Trust): string | undefined {
  return roots.length === 0
    ? "No trust root is pinned: trust.rootKeyFile in the process configuration names its public key."
    : undefined;
}

/** The largest file with a Signed object that Ruralz Control takes, in bytes. */
export const maxSignedFile = 2 << 20;

function isText(value: unknown): value is string {
  return typeof value === "string";
}

/** Reports whether a value is an object, not a list. */
function isObject(value: unknown): value is Readonly<Record<string, unknown>> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function isSigned(value: unknown): value is Signed {
  return (
    isObject(value) &&
    Object.keys(value).length === 3 &&
    [value["payload"], value["keyId"], value["signature"]].every(isText)
  );
}

function isAnchorSet(value: unknown): value is AnchorSet {
  if (!isObject(value)) {
    return false;
  }
  const { onlineKeys, pluginTrustPolicy = {}, compromisedSince = "" } = value;
  return (
    [value["version"], value["storeEpoch"], value["serverCaFingerprint"], compromisedSince].every(
      isText,
    ) &&
    isObject(pluginTrustPolicy) &&
    Array.isArray(onlineKeys) &&
    onlineKeys.every((key) => isObject(key) && isText(key["keyId"]) && isText(key["publicKey"]))
  );
}

function isRootLink(value: unknown): value is RootLink {
  return (
    isObject(value) && [value["version"], value["previousKeyId"], value["rootKey"]].every(isText)
  );
}

/** Returns the value that a JSON text holds, undefined for another text. */
function valueOf(text: string): unknown {
  try {
    return JSON.parse(text) as unknown;
  } catch {
    return undefined;
  }
}

/** Returns the bytes that a base64 text stands for, none for another text. */
function bytesOf(base64: string): Uint8Array<ArrayBuffer> {
  try {
    return Uint8Array.from(atob(base64), (character) => character.charCodeAt(0));
  } catch {
    return new Uint8Array();
  }
}

/** Returns a key's ID, the digest of its DER SubjectPublicKeyInfo in base64. */
async function keyIdOf(publicKey: string): Promise<string> {
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", bytesOf(publicKey)));
  return `sha256:${[...digest].map((byte) => byte.toString(16).padStart(2, "0")).join("")}`;
}

/** What a file is to hold, and what another one of the trust root holds instead. */
const kinds: Readonly<Record<SignedKind | "other", string>> = {
  "anchor-set": "an anchor set",
  "root-link": "a root link",
  other: "a retirement record, which ruralz control restore takes",
};

/**
 * Reads the text of a file that ruralz trust sign wrote, and fails with a sentence for the user
 * when it holds something else than was asked for.
 */
export async function readSignedFile(text: string, wanted: SignedKind): Promise<SignedFile> {
  const signed = valueOf(text);
  if (!isSigned(signed)) {
    throw new Error("This file holds no signed object, as ruralz trust sign writes it.");
  }
  const payload = valueOf(new TextDecoder().decode(bytesOf(signed.payload)));
  let found: SignedKind | "other" | undefined;
  if (isAnchorSet(payload)) {
    if (wanted === "anchor-set") {
      return { signed, content: { kind: wanted, set: payload } };
    }
    found = "anchor-set";
  } else if (isRootLink(payload)) {
    if (wanted === "root-link") {
      const next = await keyIdOf(payload.rootKey);
      return { signed, content: { kind: wanted, link: payload, next } };
    }
    found = "root-link";
  } else if (isObject(payload) && "retiredStoreEpoch" in payload) {
    found = "other";
  }
  throw new Error(
    found === undefined
      ? "The signed object of this file is not one of a trust root."
      : `This file holds ${kinds[found]}, not ${kinds[wanted]}.`,
  );
}

/** How an anchor set differs from the accepted one. */
export interface SetChanges {
  /** The IDs of the online keys that it adds and that it drops. */
  readonly adds: readonly string[];
  readonly drops: readonly string[];
  /** Whether it opens a new store epoch. */
  readonly opens: boolean;
  /** Whether it names another server CA. */
  readonly serverCa: boolean;
  /** Whether it carries another Plugin trust policy. */
  readonly policy: boolean;
  /** Since when Nodes refuse what a dropped key signed, when that is new. */
  readonly compromisedSince: string | undefined;
}

/** Returns a JSON value with the members of every object in order, to compare two. */
function ordered(value: unknown): unknown {
  if (Array.isArray(value)) {
    return value.map(ordered);
  }
  return isObject(value)
    ? Object.fromEntries(
        Object.keys(value)
          .sort()
          .map((name) => [name, ordered(value[name])]),
      )
    : value;
}

function isSame(one: unknown, other: unknown): boolean {
  return JSON.stringify(ordered(one ?? null)) === JSON.stringify(ordered(other ?? null));
}

/** Returns the IDs of the keys of an anchor set, none without one. */
export function keysOf(set: Pick<AnchorSet, "onlineKeys"> | undefined): ReadonlySet<string> {
  return new Set(set?.onlineKeys.map(({ keyId }) => keyId));
}

/** Returns how an anchor set, signed or not, differs from the accepted one. */
export function changesOf(set: UnsignedAnchorSet, accepted: AnchorSet | undefined): SetChanges {
  const [is, was] = [keysOf(set), keysOf(accepted)];
  return {
    adds: [...is].filter((id) => !was.has(id)),
    drops: [...was].filter((id) => !is.has(id)),
    opens: set.storeEpoch === undefined || set.storeEpoch === set.version,
    serverCa: accepted !== undefined && accepted.serverCaFingerprint !== set.serverCaFingerprint,
    policy: !isSame(set.pluginTrustPolicy, accepted?.pluginTrustPolicy),
    compromisedSince:
      set.compromisedSince === accepted?.compromisedSince ? undefined : set.compromisedSince,
  };
}

/** Reports whether an anchor set changes nothing about the accepted one. */
export function isUnchanged(changes: SetChanges): boolean {
  const { adds, drops, opens, serverCa, policy, compromisedSince } = changes;
  return (
    adds.length === 0 &&
    drops.length === 0 &&
    !opens &&
    !serverCa &&
    !policy &&
    compromisedSince === undefined
  );
}

/** Reports whether an anchor set was signed after the accepted one, as Ruralz Control demands. */
export function isNewer({ version }: AnchorSet, accepted: AnchorSet | undefined): boolean {
  if (accepted === undefined) {
    return true;
  }
  const later = Date.parse(version) - Date.parse(accepted.version);
  // Dates hold milliseconds, and the versions nanoseconds in texts of one form.
  return later > 0 || (later === 0 && version > accepted.version);
}

/** Which online key signs once an anchor set is accepted. */
export type NextSigner =
  /** No key of the set is held, so nothing can be signed. */
  | { readonly when: "never" }
  /** The key that signs now goes on, or none did and this one begins. */
  | { readonly when: "now" | "at once" | "once Nodes have it"; readonly keyId: string };

/**
 * Returns which online key signs once an anchor set is accepted: the newest that it lists of those
 * Ruralz Control holds, at once when the one that signs now is dropped, else once every connected
 * Node has the set.
 */
export function signerAfter(
  { onlineKeys, activeKeyId }: Trust,
  set: Pick<AnchorSet, "onlineKeys">,
): NextSigner {
  const listed = keysOf(set);
  const newest = onlineKeys.findLast(({ keyId }) => listed.has(keyId))?.keyId;
  if (newest === undefined) {
    return { when: "never" };
  }
  if (activeKeyId === undefined || !listed.has(activeKeyId)) {
    return { when: "at once", keyId: newest };
  }
  return { when: newest === activeKeyId ? "now" : "once Nodes have it", keyId: newest };
}

/**
 * Returns the anchor set that removes stolen keys: the next one without them and without its store
 * epoch, so that signing it opens a new one. An earlier time since when keys count as compromised
 * stays, as a Node may have missed the set that brought it.
 */
export function withoutKeys(
  next: UnsignedAnchorSet,
  stolen: ReadonlySet<string>,
  since: string,
): UnsignedAnchorSet {
  const { onlineKeys, serverCaFingerprint, pluginTrustPolicy, compromisedSince = since } = next;
  return {
    onlineKeys: onlineKeys.filter(({ keyId }) => !stolen.has(keyId)),
    serverCaFingerprint,
    ...(pluginTrustPolicy !== undefined && { pluginTrustPolicy }),
    compromisedSince: Date.parse(compromisedSince) < Date.parse(since) ? compromisedSince : since,
  };
}

/** Returns a file with a value as JSON, for ruralz trust sign to read. */
export function jsonFile(value: unknown): Blob {
  return new Blob([`${JSON.stringify(value, null, 2)}\n`], { type: "application/json" });
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import type { UnsignedAnchorSet } from "../../api/schema.gen";
import { inMinutes } from "../../test/browser";
import { digestOf, omit } from "../../test/fleet";
import { anchorSetOf, heldKey, keyOf, serverCa, signedOf, trustOf } from "../../test/trust";
import {
  changesOf,
  isNewer,
  isUnchanged,
  jsonFile,
  readSignedFile,
  signerAfter,
  unpinned,
  withoutKeys,
  type SignedKind,
} from "./trust";

const set = anchorSetOf("1");
const link = { version: inMinutes(0), previousKeyId: digestOf("9"), rootKey: btoa("root 7") };

describe("a file that ruralz trust sign wrote", () => {
  test("holds the anchor set it says", async () => {
    const signed = signedOf(set);
    expect(await readSignedFile(JSON.stringify(signed, null, 2), "anchor-set")).toEqual({
      signed,
      content: { kind: "anchor-set", set },
    });
  });

  test("holds the root link it says, with the next root's ID", async () => {
    const signed = signedOf(link);
    // The SHA-256 of the text "root 7".
    const next = "sha256:41d86569bcedb36f0baea79a42dca5615bd51a569f6f41ef977a4b73dd520430";
    expect(await readSignedFile(JSON.stringify(signed), "root-link")).toEqual({
      signed,
      content: { kind: "root-link", link, next },
    });
  });

  const noObject = "This file holds no signed object, as ruralz trust sign writes it.";
  const noRoot = "The signed object of this file is not one of a trust root.";
  test.each<[string, string, SignedKind, string]>([
    ["no JSON", "-----BEGIN PUBLIC KEY-----", "anchor-set", noObject],
    ["the unsigned set", JSON.stringify(set), "anchor-set", noObject],
    ["a list", "[1, 2, 3]", "anchor-set", noObject],
    ["a member more", JSON.stringify({ ...signedOf(set), a: 1 }), "anchor-set", noObject],
    ["a member less", JSON.stringify(omit(signedOf(set), "keyId")), "anchor-set", noObject],
    [
      "a member of another type",
      JSON.stringify({ ...signedOf(set), signature: 1 }),
      "anchor-set",
      noObject,
    ],
    [
      "a payload that is no base64",
      JSON.stringify({ ...signedOf(set), payload: "{}" }),
      "anchor-set",
      noRoot,
    ],
    ["a Revision", JSON.stringify(signedOf({ digest: digestOf("a") })), "anchor-set", noRoot],
    [
      "an anchor set whose keys are none",
      JSON.stringify(signedOf({ ...set, onlineKeys: [null] })),
      "anchor-set",
      noRoot,
    ],
    [
      "an anchor set whose policy is a list",
      JSON.stringify(signedOf({ ...set, pluginTrustPolicy: [] })),
      "anchor-set",
      noRoot,
    ],
    [
      "a root link in place of an anchor set",
      JSON.stringify(signedOf(link)),
      "anchor-set",
      "This file holds a root link, not an anchor set.",
    ],
    [
      "an anchor set in place of a root link",
      JSON.stringify(signedOf(set)),
      "root-link",
      "This file holds an anchor set, not a root link.",
    ],
    [
      "a retirement record",
      JSON.stringify(
        signedOf({
          version: inMinutes(0),
          retiredStoreEpoch: inMinutes(-1),
          serverCaFingerprint: serverCa,
        }),
      ),
      "anchor-set",
      "This file holds a retirement record, which ruralz control restore takes, not an anchor set.",
    ],
  ])("is refused with %s", async (_, text, wanted, message) => {
    await expect(readSignedFile(text, wanted)).rejects.toThrow(message);
  });
});

describe("an anchor set", () => {
  const next: UnsignedAnchorSet = omit(set, "version");
  const same = {
    adds: [],
    drops: [],
    opens: false,
    serverCa: false,
    policy: false,
    compromisedSince: undefined,
  };

  test("with what the accepted one holds changes nothing", () => {
    expect(changesOf(next, set)).toEqual(same);
    expect(isUnchanged(changesOf(next, set))).toBe(true);
  });

  test("with the members of its policy in another order changes nothing", () => {
    const policy = {
      mode: "enforce",
      keys: ["a", "b"],
      identities: [{ issuer: "i", subject: "s" }],
    };
    const turned = {
      identities: [{ subject: "s", issuer: "i" }],
      keys: ["a", "b"],
      mode: "enforce",
    };
    const accepted = { ...set, pluginTrustPolicy: policy };
    expect(changesOf({ ...next, pluginTrustPolicy: turned }, accepted)).toEqual(same);
    expect(
      changesOf({ ...next, pluginTrustPolicy: { ...turned, keys: ["b", "a"] } }, accepted).policy,
    ).toBe(true);
  });

  test.each<[string, UnsignedAnchorSet, Partial<ReturnType<typeof changesOf>>]>([
    [
      "with other keys adds and drops them",
      { ...next, onlineKeys: [keyOf("2")] },
      { adds: [digestOf("2")], drops: [digestOf("1")] },
    ],
    ["without a store epoch opens one", omit(next, "storeEpoch"), { opens: true }],
    [
      "that was signed as it opened one says so",
      { ...set, version: set.storeEpoch },
      { opens: true },
    ],
    [
      "of another server CA names it",
      { ...next, serverCaFingerprint: digestOf("7") },
      { serverCa: true },
    ],
    ["with a first policy brings it", { ...next, pluginTrustPolicy: {} }, { policy: true }],
    [
      "that counts keys as compromised says since when",
      { ...next, compromisedSince: inMinutes(-9) },
      { compromisedSince: inMinutes(-9) },
    ],
  ])("%s", (_, changed, want) => {
    const changes = changesOf(changed, set);
    expect(changes).toEqual({ ...same, ...want });
    expect(isUnchanged(changes)).toBe(false);
  });

  test("before any was accepted adds its keys and opens the epoch", () => {
    expect(changesOf(omit(next, "storeEpoch"), undefined)).toEqual({
      ...same,
      adds: [digestOf("1")],
      opens: true,
    });
  });

  test.each([
    ["is newer than none", "2026-12-10T09:00:00Z", undefined, true],
    ["is newer by a day", "2026-12-11T09:00:00Z", set, true],
    ["is newer by a nanosecond", "2026-12-10T09:00:00.000000003Z", set, true],
    ["is the accepted one", set.version, set, false],
    ["is older by a nanosecond", "2026-12-10T09:00:00.000000001Z", set, false],
    ["is older by a day", "2026-12-09T09:00:00Z", set, false],
  ])("%s", (_, version, accepted, want) => {
    expect(isNewer({ ...set, version }, accepted)).toBe(want);
  });
});

describe("the key that signs once a set is accepted", () => {
  const trust = trustOf({
    onlineKeys: [heldKey("1", "active", -90), heldKey("2", "new", -5)],
  });

  test.each([
    ["goes on when no newer one is listed", "1", { when: "now", keyId: digestOf("1") }],
    ["waits for the Nodes beside it", "12", { when: "once Nodes have it", keyId: digestOf("2") }],
    ["is the newest left when it is dropped", "2", { when: "at once", keyId: digestOf("2") }],
    ["is none when no listed key is held", "3", { when: "never" }],
  ])("%s", (_, digits, want) => {
    expect(signerAfter(trust, anchorSetOf(digits))).toEqual(want);
  });

  test("is the first one where none signs yet", () => {
    expect(signerAfter(omit(trust, "activeKeyId"), anchorSetOf("12"))).toEqual({
      when: "at once",
      keyId: digestOf("2"),
    });
  });
});

describe("the set that removes a stolen key", () => {
  const next: UnsignedAnchorSet = {
    ...omit(anchorSetOf("12"), "version"),
    pluginTrustPolicy: { mode: "warn" },
  };

  test("drops the key and the store epoch, and says since when it is stolen", () => {
    expect(withoutKeys(next, new Set([digestOf("1")]), inMinutes(-30))).toEqual({
      onlineKeys: [keyOf("2")],
      serverCaFingerprint: serverCa,
      pluginTrustPolicy: { mode: "warn" },
      compromisedSince: inMinutes(-30),
    });
  });

  test.each([
    ["keeps an earlier theft", -90, -90],
    ["takes a theft before the one it knew", -10, -30],
  ])("%s", (_, known, want) => {
    const was = { ...next, compromisedSince: inMinutes(known) };
    expect(withoutKeys(was, new Set(), inMinutes(-30)).compromisedSince).toBe(inMinutes(want));
  });
});

test("a file to sign holds the value as indented JSON", async () => {
  const file = jsonFile({ onlineKeys: [] });
  expect(file.type).toBe("application/json");
  expect(await file.text()).toBe('{\n  "onlineKeys": []\n}\n');
});

test("without a pinned root nothing of it can be accepted", () => {
  expect(unpinned(trustOf())).toBeUndefined();
  expect(unpinned(trustOf({ roots: [] }))).toMatch(/^No trust root is pinned/);
});

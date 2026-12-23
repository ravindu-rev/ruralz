// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import {
  revocationTypeValues,
  type RevocationItem,
  type RevocationState,
} from "../../api/schema.gen";
import { inMinutes, now } from "../../test/browser";
import {
  errorsOf,
  fullnessOf,
  itemOf,
  kinds,
  momentOf,
  textError,
  valuesOf,
  type Values,
} from "./item";

const at = now;
const digest = `sha256:${"a".repeat(64)}`;

test.each([
  ["the seconds of a token", " 1798038000 ", "2026-12-23T15:00:00.000Z"],
  ["RFC 3339", "2026-12-22T15:00:00Z", "2026-12-22T15:00:00.000Z"],
  ["RFC 3339 with an offset", "2026-12-22T16:00:00+01:00", "2026-12-22T15:00:00.000Z"],
  ["the form of openssl", "Mar  1 00:00:00 2027 GMT", "2027-03-01T00:00:00.000Z"],
])("a time is read in %s", (_, text, want) => {
  expect(new Date(momentOf(text) ?? 0).toISOString()).toBe(want);
});

test.each(["", "soon", "9".repeat(20)])("%j is no time", (text) => {
  expect(momentOf(text)).toBeUndefined();
});

describe("what is typed becomes an item", () => {
  test.each<[string, RevocationItem["type"], Partial<Values>, RevocationItem]>([
    [
      "of a token, with its subject and its exp",
      "jwt",
      { issuer: " https://idp ", jti: "j ", subject: "u", exp: "1797951600" },
      {
        type: "jwt",
        issuer: "https://idp",
        jti: "j",
        subject: "u",
        exp: "2026-12-22T15:00:00.000Z",
      },
    ],
    [
      "of a token that lasts as long as any without its exp",
      "jwt",
      { issuer: "https://idp", jti: "j" },
      { type: "jwt", issuer: "https://idp", jti: "j", exp: inMinutes(24 * 60) },
    ],
    [
      "of a subject with a cut-off",
      "subject",
      { issuer: "https://idp", subject: "u", cutOff: "2026-12-22T13:00:00Z" },
      { type: "subject", issuer: "https://idp", subject: "u", cutOff: "2026-12-22T13:00:00.000Z" },
    ],
    [
      "of a subject, whose cut-off Ruralz Control takes from its clock",
      "subject",
      { issuer: "https://idp", subject: "u" },
      { type: "subject", issuer: "https://idp", subject: "u" },
    ],
    [
      "of a key",
      "key",
      { issuer: "https://idp", kid: "2026-09" },
      { type: "key", issuer: "https://idp", kid: "2026-09" },
    ],
    [
      "of an API key, its hash in lower case",
      "api-key",
      { hash: digest.toUpperCase() },
      { type: "api-key", hash: digest },
    ],
    ["of a user", "basic", { username: "partner-a" }, { type: "basic", username: "partner-a" }],
    [
      "of a certificate, its serial number without colons and leading zeros",
      "certificate",
      { issuer: "CN=CA", serial: "00:1A:2b", notAfter: "Mar  1 00:00:00 2027 GMT" },
      {
        type: "certificate",
        issuer: "CN=CA",
        serial: "1a2b",
        notAfter: "2027-03-01T00:00:00.000Z",
      },
    ],
  ])("%s", (_, type, typed, want) => {
    const values = { ...valuesOf(undefined), ...typed };
    expect(itemOf(type, values, at)).toEqual(want);
    expect(Object.values(errorsOf(type, values, at)).every((error) => error === undefined)).toBe(
      true,
    );
    // An entry goes into the form of another one as it is.
    expect(itemOf(type, valuesOf(want), at)).toEqual(want);
  });
});

describe("what cannot be revoked is told beside its field", () => {
  test.each(revocationTypeValues)("everything that %s needs is missing", (type) => {
    const missing = Object.entries(errorsOf(type, valuesOf(undefined), at))
      .filter(([, error]) => error !== undefined)
      .map(([name]) => name);
    expect(missing).toEqual(
      kinds[type].fields.filter(({ optional }) => optional !== true).map(({ name }) => name),
    );
  });

  test.each<[string, RevocationItem["type"], keyof Values, string, string | undefined]>([
    ["a text over 1,024 bytes", "key", "kid", "é".repeat(513), "This holds more than 1,024 bytes."],
    ["a text of 1,024 bytes", "key", "kid", "é".repeat(512), undefined],
    [
      "a key instead of its hash",
      "api-key",
      "hash",
      "rz_live_1",
      "This is not sha256: and 64 hexadecimal digits.",
    ],
    [
      "a serial number that is not hexadecimal",
      "certificate",
      "serial",
      "xyz",
      "This is not a number of at most 40 hexadecimal digits.",
    ],
    [
      "a serial number that is too long",
      "certificate",
      "serial",
      "1".repeat(41),
      "This is not a number of at most 40 hexadecimal digits.",
    ],
    [
      "a serial number of 20 octets",
      "certificate",
      "serial",
      "0".repeat(8) + "f".repeat(40),
      undefined,
    ],
    ["the serial number zero", "certificate", "serial", "00", undefined],
    ["no time", "jwt", "exp", "soon", "This is no time. Write one as 2026-12-22T15:00:00Z."],
    [
      "a token that Nodes refuse already",
      "jwt",
      "exp",
      inMinutes(-1),
      "This is over, so Nodes refuse it already.",
    ],
    ["a token within the clock skew", "jwt", "exp", inMinutes(-0.9), undefined],
    [
      "a certificate that has expired",
      "certificate",
      "notAfter",
      inMinutes(-2),
      "This is over, so Nodes refuse it already.",
    ],
    [
      "a cut-off ahead",
      "subject",
      "cutOff",
      inMinutes(1.1),
      "This lies ahead: a cut-off is now at the latest.",
    ],
    ["a cut-off within the clock skew", "subject", "cutOff", inMinutes(1), undefined],
    [
      "a cut-off that no living token precedes",
      "subject",
      "cutOff",
      inMinutes(-24 * 60 - 1),
      "Every token that was issued before this has expired.",
    ],
    ["the oldest cut-off", "subject", "cutOff", inMinutes(-24 * 60), undefined],
  ])("%s", (_, type, name, text, want) => {
    expect(errorsOf(type, { ...valuesOf(undefined), [name]: text }, at)[name]).toBe(want);
  });

  test("a reason is needed, and takes 1,024 bytes", () => {
    expect(textError(" ")).toBe("This is needed.");
    expect(textError("a".repeat(1_025))).toBe("This holds more than 1,024 bytes.");
    expect(textError("a".repeat(1_024))).toBeUndefined();
  });
});

test.each<[string, number, number, string | undefined]>([
  ["below 80% is no concern", 79_999, 0, undefined],
  ["at 80% is near its cap", 80_000, 0, "Over 80% full"],
  ["has room up to what is kept for IdP keys", 98_999, 0, "Over 80% full"],
  ["takes only IdP keys after that", 99_000, 0, "Full but for IdP keys"],
  ["counts the keys it holds as part of what is kept", 99_000, 1, "Over 80% full"],
  ["takes only IdP keys at the cap of the others", 99_001, 1, "Full but for IdP keys"],
  ["with more keys than are kept has room to its cap", 99_999, 2_000, "Over 80% full"],
  ["is full at its cap", 100_000, 2_000, "Full"],
])("a list of a Cluster %s", (_, entries, key, want) => {
  const state: RevocationState = {
    cluster: "prod-eu",
    sequence: 1,
    markIssuedAt: inMinutes(0),
    markAgeSeconds: 0,
    entries,
    byType: { jwt: entries - key, key },
    cap: 100_000,
    reservedKeys: 1_000,
    keysServed: [],
  };
  expect(fullnessOf(state)?.text).toBe(want);
});

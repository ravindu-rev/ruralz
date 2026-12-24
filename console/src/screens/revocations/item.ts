// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { RevocationItem, RevocationState, RevocationType } from "../../api/schema.gen";
import type { FieldErrors } from "../../ui/Form";
import type { State } from "../../ui/Badge";

const second = 1_000;
const hour = 3_600 * second;

/** The longest a token may live, in milliseconds (target). */
const tokenLifetime = 24 * hour;

/** How long an entry goes on refusing after what it names has ended, in milliseconds (target). */
const clockSkew = 60 * second;

/** The most bytes of a text (target). */
const maxText = 1_024;

/** The most digits of a certificate's serial number, 20 octets (RFC 5280). */
const maxSerial = 40;

/** What names a credential of each type, as the fields of a form hold it. */
export const memberNames = [
  "issuer",
  "jti",
  "subject",
  "kid",
  "hash",
  "username",
  "serial",
  "exp",
  "cutOff",
  "notAfter",
] as const;

type Member = (typeof memberNames)[number];

/** The members of an item as they are typed, those of the other types included. */
export type Values = Readonly<Record<Member, string>>;

/** One field of the form of a type. */
interface Field {
  readonly name: Member;
  readonly label: string;
  readonly hint: string;
  readonly optional?: boolean;
  readonly time?: boolean;
}

/** What is told of the entries of one type. */
interface Kind {
  readonly name: string;
  /** What one of them and several are called within a sentence. */
  readonly nouns: readonly [one: string, several: string];
  /** What an entry refuses, and until when. */
  readonly means: string;
  readonly fields: readonly Field[];
}

const issuer: Field = {
  name: "issuer",
  label: "Issuer",
  hint: "The iss of its tokens, letter for letter.",
};

/** The types of docs/architecture/08-security-and-identity.md, "Revocation items". */
export const kinds: Readonly<Record<RevocationType, Kind>> = {
  jwt: {
    name: "Token",
    nouns: ["token", "tokens"],
    means: "Nodes refuse this one token, until 60 s after it expires.",
    fields: [
      issuer,
      { name: "jti", label: "Token ID", hint: "The token's jti." },
      {
        name: "subject",
        label: "Subject, optional",
        hint: "The token's sub, so that a later cut-off of the subject takes this entry's place.",
        optional: true,
      },
      {
        name: "exp",
        label: "Expires, optional",
        hint: "The token's exp, or a time such as 2026-12-22T15:00:00Z. Without it the entry lasts as long as any token, 24 hours.",
        optional: true,
        time: true,
      },
    ],
  },
  subject: {
    name: "Subject",
    nouns: ["subject", "subjects"],
    means:
      "Nodes refuse the subject's tokens that were issued before the cut-off, or that do not say when. The entry ends once all of them have expired, 24 hours and 60 s after the cut-off.",
    fields: [
      issuer,
      { name: "subject", label: "Subject", hint: "The sub of its tokens." },
      {
        name: "cutOff",
        label: "Cut-off, optional",
        hint: "A time such as 2026-12-22T15:00:00Z. Without it, now.",
        optional: true,
        time: true,
      },
    ],
  },
  key: {
    name: "IdP key",
    nouns: ["IdP key", "IdP keys"],
    means:
      "Nodes refuse the key and every token that it signed. The entry stays until you remove it, or until no Node has seen the key in the issuer's JWKS for 30 hours.",
    fields: [issuer, { name: "kid", label: "Key ID", hint: "The key's kid in the issuer's JWKS." }],
  },
  "api-key": {
    name: "API key",
    nouns: ["API key", "API keys"],
    means:
      "Nodes refuse the key. The entry stays while a Revision that can still reach a Node holds the hash, so remove it from the Consumer too.",
    fields: [
      {
        name: "hash",
        label: "Hash",
        hint: "As the key's Consumer holds it: sha256: and 64 hexadecimal digits.",
      },
    ],
  },
  basic: {
    name: "Basic user",
    nouns: ["basic user", "basic users"],
    means:
      "Nodes refuse the user whatever the password. The entry stays while a Revision that can still reach a Node declares the user, so give the Consumer another username.",
    fields: [{ name: "username", label: "Username", hint: "As the user's Consumer names it." }],
  },
  certificate: {
    name: "Client certificate",
    nouns: ["client certificate", "client certificates"],
    means: "Nodes refuse the certificate, until 60 s after it expires.",
    fields: [
      {
        name: "issuer",
        label: "Issuer",
        hint: "What openssl x509 -noout -issuer prints after issuer=.",
      },
      { name: "serial", label: "Serial number", hint: "In hexadecimal, with or without colons." },
      {
        name: "notAfter",
        label: "Expires",
        hint: "What openssl x509 -noout -enddate prints after notAfter=, or a time such as 2027-03-01T00:00:00Z.",
        time: true,
      },
    ],
  },
};

/** Returns an item as a form holds it, empty for none. */
export function valuesOf(item: RevocationItem | undefined): Values {
  const members: Partial<Values> = item ?? {};
  return Object.fromEntries(memberNames.map((name) => [name, members[name] ?? ""])) as Values;
}

/**
 * Reads a time as tokens and tools write it: seconds since 1970, RFC 3339, or the form of openssl.
 * It returns milliseconds since 1970, undefined for what is no time.
 */
export function momentOf(text: string): number | undefined {
  const value = text.trim();
  const at = /^[0-9]+$/.test(value) ? Number(value) * second : Date.parse(value);
  return Number.isNaN(new Date(at).getTime()) ? undefined : at;
}

/** Returns a time that was typed as the API takes it. */
function timeOf(text: string): string {
  return new Date(momentOf(text) ?? Number.NaN).toISOString();
}

/** Returns a serial number as the entries write it, without colons and leading zeros. */
function serialOf(text: string): string {
  return text
    .trim()
    .replaceAll(":", "")
    .toLowerCase()
    .replace(/^0+(?=.)/, "");
}

/** Returns the item that the values name, once they have no errors; a token's time may be left out. */
export function itemOf(type: RevocationType, values: Values, now: number): RevocationItem {
  const text = (name: Member) => values[name].trim();
  switch (type) {
    case "jwt":
      return {
        type,
        issuer: text("issuer"),
        jti: text("jti"),
        ...(text("subject") !== "" && { subject: text("subject") }),
        exp: text("exp") === "" ? new Date(now + tokenLifetime).toISOString() : timeOf(values.exp),
      };
    case "subject":
      return {
        type,
        issuer: text("issuer"),
        subject: text("subject"),
        ...(text("cutOff") !== "" && { cutOff: timeOf(values.cutOff) }),
      };
    case "key":
      return { type, issuer: text("issuer"), kid: text("kid") };
    case "api-key":
      return { type, hash: text("hash").toLowerCase() };
    case "basic":
      return { type, username: text("username") };
    case "certificate":
      return {
        type,
        issuer: text("issuer"),
        serial: serialOf(values.serial),
        notAfter: timeOf(values.notAfter),
      };
  }
}

/** Says why a text of a form cannot be sent, undefined for one that can. */
export function textError(text: string, optional = false): string | undefined {
  const value = text.trim();
  if (value === "") {
    return optional ? undefined : "This is needed.";
  }
  return new TextEncoder().encode(value).length > maxText
    ? "This holds more than 1,024 bytes."
    : undefined;
}

/** Says what is wrong with each field of a type, which Ruralz Control would refuse. */
export function errorsOf(type: RevocationType, values: Values, now: number): FieldErrors {
  return Object.fromEntries(
    kinds[type].fields.map(({ name, optional, time }) => [
      name,
      textError(values[name], optional) ??
        (time === true && values[name].trim() !== ""
          ? timeError(name, values[name], now)
          : formError(name, values[name])),
    ]),
  );
}

/** Says why a text is not of its member's form. */
function formError(name: Member, text: string): string | undefined {
  if (name === "hash" && !/^sha256:[0-9a-f]{64}$/i.test(text.trim())) {
    return "This is not sha256: and 64 hexadecimal digits.";
  }
  const serial = serialOf(text);
  if (name === "serial" && !(/^[0-9a-f]+$/.test(serial) && serial.length <= maxSerial)) {
    return `This is not a number of at most ${maxSerial} hexadecimal digits.`;
  }
  return undefined;
}

/** Says why a time is none, or one at which there is nothing to refuse. */
function timeError(name: Member, text: string, now: number): string | undefined {
  const at = momentOf(text);
  if (at === undefined) {
    return "This is no time. Write one as 2026-12-22T15:00:00Z.";
  }
  if (name === "cutOff") {
    if (at > now + clockSkew) {
      return "This lies ahead: a cut-off is now at the latest.";
    }
    return at + tokenLifetime + clockSkew <= now
      ? "Every token that was issued before this has expired."
      : undefined;
  }
  return at + clockSkew <= now ? "This is over, so Nodes refuse it already." : undefined;
}

/** How full a Cluster's list is, undefined while that is no concern. */
export function fullnessOf({
  entries,
  cap,
  reservedKeys,
  byType,
}: RevocationState): State | undefined {
  const keys = byType["key"] ?? 0;
  if (entries >= cap) {
    return { tone: "bad", text: "Full" };
  }
  if (entries - keys + Math.max(keys, reservedKeys) >= cap) {
    return { tone: "bad", text: "Full but for IdP keys" };
  }
  return entries >= 0.8 * cap ? { tone: "warn", text: "Over 80% full" } : undefined;
}

/** The oldest that the newest high-water mark is while Nodes take it, in seconds (target). */
export const maxMarkAge = 30;

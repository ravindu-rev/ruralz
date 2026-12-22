// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/** One step of a path as the API writes it: a member, a position or a keyed entry. */
export type Step = string | number | Readonly<Record<string, unknown>>;

/** What a string shows without quotes, so that it cannot be taken for anything else. */
const bare = /^[A-Za-z0-9_./:@*-]+$/;

/** A string that reads as a value of another type, which quotes tell apart. */
const ambiguous = /^(?:true|false|null|-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?)$/;

/** A member's name that needs no brackets in a path. */
const member = /^[A-Za-z_$][A-Za-z0-9_$-]*$/;

/**
 * What the eye cannot see or tell apart: controls, format characters such as a bidirectional
 * override, private and unassigned ones, and every space but the usual one.
 */
const invisible = /[\p{C}\p{Zl}\p{Zp}]|(?! )\p{Zs}/gu;

/** Returns a text with every invisible character written as its code, so it cannot hide anything. */
export function printable(text: string): string {
  return text.replaceAll(invisible, (found) => {
    const code = (found.codePointAt(0) ?? 0).toString(16);
    return code.length > 4 ? `\\U${code.padStart(8, "0")}` : `\\u${code.padStart(4, "0")}`;
  });
}

/** Where a text holds its first invisible character, and the character as its code. */
export interface Hidden {
  /** Counted from 1. */
  readonly line: number;
  readonly code: string;
}

/** Returns the first invisible character of a text but tabs and the ends of its lines. */
export function hiddenIn(text: string): Hidden | undefined {
  const lines = text.split(/\r\n?|\n/);
  for (const [index, line] of lines.entries()) {
    const [found] = line.replaceAll("\t", "").match(invisible) ?? [];
    if (found !== undefined) {
      return { line: index + 1, code: printable(found) };
    }
  }
  return undefined;
}

/** Returns the lines of a text, each with its invisible characters written as their codes. */
export function printableLines(text: string): string[] {
  return text.split("\n").map((line) => printable(line.replaceAll("\t", "    ")));
}

/**
 * Writes a value of a Bundle as ruralz bundle diff does: a plain word as it is, any other string
 * quoted, everything else as JSON.
 */
export function valueText(value: unknown): string {
  if (typeof value === "string" && bare.test(value) && !ambiguous.test(value)) {
    return value;
  }
  return printable(JSON.stringify(value ?? null));
}

/**
 * Writes the path of a field as ruralz bundle diff and validate do, such as
 * spec.policies[name=waf].config.limits[0].
 */
export function pathText(path: readonly unknown[]): string {
  let text = "";
  for (const step of path) {
    if (typeof step === "string") {
      const named = member.test(step);
      text += named ? (text === "" ? step : `.${step}`) : `[${printable(JSON.stringify(step))}]`;
    } else if (typeof step === "object" && step !== null) {
      const [key = "item", value] = Object.entries(step)[0] ?? [];
      const plain = typeof value === "string" && bare.test(value);
      text += `[${key}=${plain ? value : printable(JSON.stringify(value ?? null))}]`;
    } else {
      text += `[${String(step)}]`;
    }
  }
  return text;
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Diagnostic, Problem } from "./schema.gen";

/** A problem document the REST API answered. */
export class ProblemError extends Error {
  override readonly name = "ProblemError";
  readonly status: number;
  /** The RZ code, such as RZ-CP-007. */
  readonly code: string;
  readonly requestId: string;
  /** Whether the operation needs a fresh TOTP code, or refused the one it got. */
  readonly stepUp: boolean;
  /** The findings of a refused Bundle or definition. */
  readonly diagnostics: readonly Diagnostic[];
  /** The Rollout that was recorded and waits for an approval, which RZ-CP-006 names. */
  readonly rollout: string | undefined;
  /** How long the answer asks to wait before the next try, in milliseconds. */
  readonly retryAfter: number | undefined;

  constructor(problem: Problem, retryAfter?: number) {
    super(detailOf(problem));
    this.status = problem.status;
    this.code = problem.code;
    this.requestId = problem.requestId;
    this.stepUp = problem.stepUp ?? false;
    this.diagnostics = problem.diagnostics ?? [];
    this.rollout = problem.rollout;
    this.retryAfter = retryAfter;
  }
}

/**
 * A request without an answer the Console can read: no connection, no answer in time, or one that
 * is not the API's.
 */
export class UnreachableError extends Error {
  override readonly name = "UnreachableError";
}

/** Returns a problem's detail as a sentence, without the code that is shown beside it. */
function detailOf({ code, title, detail = title }: Problem): string {
  return sentence(detail.replaceAll(`${code}: `, ""));
}

/**
 * A first word that is no name, as a file's or a Cluster's would be. A hyphen marks a name, but in
 * sign-in, the one such word that begins messages of Ruralz Control.
 */
const word = /^(?:sign-in|\p{L}[\p{L}']*)(?![^\s,;:.!?]|[.:]\S)/u;

/** Returns a message with a capital first letter, unless a name begins it, and a final period. */
export function sentence(message: string): string {
  const text = message.trim();
  if (text === "") {
    return "";
  }
  const first = word.test(text) ? text.charAt(0).toUpperCase() : text.charAt(0);
  return first + text.slice(1) + (/[.!?]$/.test(text) ? "" : ".");
}

/** Reports whether a value is a problem document. */
export function isProblem(value: unknown): value is Problem {
  if (typeof value !== "object" || value === null) {
    return false;
  }
  const doc = value as Partial<Record<keyof Problem, unknown>>;
  return (
    typeof doc.title === "string" &&
    typeof doc.status === "number" &&
    typeof doc.code === "string" &&
    typeof doc.requestId === "string"
  );
}

/**
 * Reports whether reading again later may succeed without a change by the user. A refused session
 * may too: a replica that has not applied the sign-in yet refuses it for a moment, and a session
 * that ended closes the screen.
 */
export function isTransient(error: Error): boolean {
  return (
    error instanceof UnreachableError ||
    (error instanceof ProblemError && (error.status >= 500 || error.status === 401))
  );
}

/** Returns what was thrown as an Error. */
export function asError(thrown: unknown): Error {
  return thrown instanceof Error ? thrown : new Error(String(thrown));
}

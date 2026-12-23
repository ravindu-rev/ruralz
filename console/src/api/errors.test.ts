// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import {
  ProblemError,
  UnreachableError,
  asError,
  isProblem,
  isTransient,
  sentence,
} from "./errors";
import type { Problem } from "./schema.gen";

const problem: Problem = { title: "Conflict", status: 409, code: "RZ-CP-019", requestId: "r-1" };

describe("ProblemError", () => {
  test("carries what the problem document says", () => {
    const diagnostics = [{ code: "RZ-CFG-001", severity: "error", message: "bad" }] as const;
    const error = new ProblemError({ ...problem, stepUp: true, diagnostics }, 5_000);
    expect(error).toMatchObject({
      status: 409,
      code: "RZ-CP-019",
      requestId: "r-1",
      stepUp: true,
      diagnostics,
      retryAfter: 5_000,
    });
  });

  test("names the Rollout that waits for an approval", () => {
    const held = { ...problem, code: "RZ-CP-006", rollout: "01JZXV5E2W8Q4N7M3K6T9R0PAB" };
    expect(new ProblemError(held).rollout).toBe("01JZXV5E2W8Q4N7M3K6T9R0PAB");
    expect(new ProblemError(problem).rollout).toBeUndefined();
  });

  test("has neither step-up nor diagnostics by default", () => {
    expect(new ProblemError(problem)).toMatchObject({ stepUp: false, diagnostics: [] });
  });

  test.each([
    ["the detail as a sentence", "it leads now", "It leads now."],
    ["without its code in front", "RZ-CP-019: it leads now", "It leads now."],
    ["without its code inside", "forward: RZ-CP-019: it leads", "Forward: it leads."],
    ["the title without a detail", undefined, "Conflict."],
  ])("says %s", (_, detail, message) => {
    const document = detail === undefined ? problem : { ...problem, detail };
    expect(new ProblemError(document).message).toBe(message);
  });
});

test.each([
  ["", ""],
  ["  not found ", "Not found."],
  ["Is it?", "Is it?"],
  ["Stop!", "Stop!"],
  ["it leads: wait", "It leads: wait."],
  ["routes/orders.yaml changed", "routes/orders.yaml changed."],
  ["ruralz.yaml: no Gateway", "ruralz.yaml: no Gateway."],
  ["prod-eu is paused", "prod-eu is paused."],
  ["sign-in is locked", "Sign-in is locked."],
  ["orders", "Orders."],
])("sentence(%j) is %j", (text, want) => {
  expect(sentence(text)).toBe(want);
});

test.each([
  ["a problem document", problem, true],
  ["a missing code", { ...problem, code: undefined }, false],
  ["a status that is no number", { ...problem, status: "409" }, false],
  ["a missing request ID", { title: "x", status: 502, code: "RZ-CP-004" }, false],
  ["null", null, false],
  ["a text", "problem", false],
])("isProblem of %s is %s", (_, value, want) => {
  expect(isProblem(value)).toBe(want);
});

test.each([
  ["no answer", new UnreachableError("gone"), true],
  ["a server's failure", new ProblemError({ ...problem, status: 503 }), true],
  ["a refused session, which a trailing replica may cause", refused(401), true],
  ["a refused role", refused(403), false],
  ["a refused request", refused(400), false],
  ["a defect of the Console", new TypeError("x"), false],
])("isTransient of %s is %s", (_, error, want) => {
  expect(isTransient(error)).toBe(want);
});

function refused(status: number): ProblemError {
  return new ProblemError({ ...problem, status });
}

test("asError keeps an Error and wraps anything else", () => {
  const error = new Error("x");
  expect(asError(error)).toBe(error);
  expect(asError("broken")).toEqual(new Error("broken"));
});

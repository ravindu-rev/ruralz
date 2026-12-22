// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import { Drafts, type Draft } from "./drafts";

const draft = (text: string): Draft => ({
  base: "c1",
  edits: new Map([["ruralz.yaml", { was: { text: "a" }, is: { text } }]]),
});

/** Reports whether the browser would ask before it closes the page. */
function asks(): boolean {
  return !window.dispatchEvent(new Event("beforeunload", { cancelable: true }));
}

describe("the edits that are not submitted", () => {
  test("are kept by Environment, the last one of each", () => {
    const drafts = new Drafts();
    drafts.open("ann");
    drafts.keep("prod", draft("b"));
    drafts.keep("staging", draft("c"));
    drafts.keep("prod", draft("d"));
    expect([...drafts.getSnapshot().drafts]).toEqual([
      ["prod", draft("d")],
      ["staging", draft("c")],
    ]);
    drafts.drop("prod");
    expect([...drafts.getSnapshot().drafts.keys()]).toEqual(["staging"]);
    drafts.clear();
  });

  test("are forgotten once they change nothing", () => {
    const drafts = new Drafts();
    drafts.keep("prod", draft("b"));
    drafts.keep("prod", { base: "c1", edits: new Map() });
    expect(drafts.getSnapshot().drafts.size).toBe(0);
  });

  test("stay for the same user and are gone for another", () => {
    const drafts = new Drafts();
    drafts.open("ann");
    drafts.keep("prod", draft("b"));
    drafts.open("ann");
    expect(drafts.getSnapshot().drafts.size).toBe(1);
    drafts.open("bo");
    expect(drafts.getSnapshot()).toEqual({ user: "bo", drafts: new Map() });
  });

  test("have the browser ask before the page closes, only while there is one", () => {
    const drafts = new Drafts();
    expect(asks()).toBe(false);
    drafts.keep("prod", draft("b"));
    expect(asks()).toBe(true);
    drafts.drop("prod");
    expect(asks()).toBe(false);
    drafts.keep("prod", draft("b"));
    drafts.clear();
    expect(asks()).toBe(false);
  });
});

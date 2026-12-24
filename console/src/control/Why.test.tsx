// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render } from "@testing-library/react";
import { expect, test } from "vitest";
import { digestOf } from "../test/fleet";
import { textOf } from "../test/render";
import { reasonText, Why } from "./Why";

/** A finding about a rendered Revision as a Node words it. */
const found = (what: string, severity = "error", code = "RZ-CFG-026") =>
  `${digestOf("a")}:1:1408 ${severity} ${code} ${what}`;

const consumer = "Consumer/partner spec.credentials.apiKeys[name=primary].secretRef: no such file";
const upstream = "Upstream/orders spec.tls.caCertificate: no such file";

test.each<[string, string | undefined, string | undefined, string]>([
  ["is a sentence", undefined, "paused by ann", "Paused by ann."],
  ["is nothing without one", "RZ-CFG-026", undefined, ""],
  ["leaves out the code shown beside it", "RZ-CP-023", "RZ-CP-023: it is gone", "It is gone."],
  ["keeps a code that is not shown", undefined, "RZ-CP-023: it is gone", "RZ-CP-023: it is gone."],
  ["leaves out a place that no file has", "RZ-CFG-026", found(consumer), `${consumer}.`],
  [
    "keeps another code than the one shown",
    "RZ-CFG-033",
    found(consumer),
    `RZ-CFG-026: ${consumer}.`,
  ],
  [
    "tells several findings apart",
    "RZ-CFG-026",
    `${found(consumer)} ${found(upstream)} ${found("Route/a spec: old", "warning", "RZ-CFG-013")}`,
    `${consumer}; RZ-CFG-026: ${upstream}; warning RZ-CFG-013: Route/a spec: old.`,
  ],
  [
    "names a code once before the finding of it",
    undefined,
    `it refused the Revision with RZ-CFG-026: ${found(consumer)}`,
    `It refused the Revision with RZ-CFG-026: ${consumer}.`,
  ],
  [
    "quotes a Node within a sentence",
    "RZ-CFG-026",
    `Node eu-1 refused the Revision with RZ-CFG-026: ${found(consumer)}, which reproduces from it`,
    `Node eu-1 refused the Revision with ${consumer}, which reproduces from it.`,
  ],
  [
    "keeps a digest that names no place",
    undefined,
    `it runs ${digestOf("a")}`,
    `It runs ${digestOf("a")}.`,
  ],
])("a reason %s", (_, code, reason, want) => {
  expect(reasonText(code, reason)).toBe(want);
});

test.each<[string, string | undefined, string]>([
  ["after the reason", "RZ-CP-023: it is gone", "It is gone. RZ-CP-023"],
  ["alone without a reason", undefined, "RZ-CP-023"],
  ["no second time after a reason that ends with it", "it said RZ-CP-023", "It said RZ-CP-023."],
])("the code stands %s", (_, reason, want) => {
  const { container } = render(<Why code="RZ-CP-023" reason={reason} />);
  expect(textOf(container)).toBe(want);
});

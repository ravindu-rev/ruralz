// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render } from "@testing-library/react";
import { expect, test } from "vitest";
import type { Revision } from "../api/schema.gen";
import { textOf } from "../test/render";
import { Signers } from "./Signers";

const artifact = `ghcr.io/acme/geo-block@sha256:${"1".repeat(64)}`;
const key = `key sha256:${"2".repeat(64)}`;

test.each<[string, Revision["signatures"], string]>([
  [
    "everyone whose signature verified",
    [{ artifact, signers: ["https://issuer.example ci@acme.example", key] }],
    "Signed by https://issuer.example ci@acme.exampleSigned by key sha256:222222222222…Copy",
  ],
  [
    "why none verified, which the mode warn lets pass",
    [{ artifact, unverified: "no signature by a trusted identity" }],
    "Not verified No signature by a trusted identity.",
  ],
  ["that nothing was checked", [{ artifact }], "Not checked"],
  [
    "nothing of another artifact",
    [{ artifact: artifact.replace("geo-block", "other"), signers: [key] }],
    "Not checked",
  ],
  [
    "no invisible character of a certificate's subject",
    [{ artifact, signers: ["https://issuer.example \u202Emoc.emca"] }],
    "Signed by https://issuer.example \\u202emoc.emca",
  ],
])("says %s", (_, signatures, want) => {
  const { container } = render(<Signers revision={{ signatures }} artifact={artifact} />);
  expect(textOf(container)).toBe(want);
});

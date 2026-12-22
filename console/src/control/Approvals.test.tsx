// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test } from "vitest";
import type { Approval } from "../api/schema.gen";
import { inMinutes } from "../test/browser";
import { renderWith, textOf } from "../test/render";
import { Facts } from "../ui/Facts";
import { approvalsFact } from "./Approvals";

const bo: Approval = { user: "bo", at: inMinutes(-5) };
const cy: Approval = { user: "cy", at: inMinutes(-65) };

test.each<[string, readonly Approval[], number, string]>([
  ["who gave them and when", [cy], 2, "Approvals1 of 2 approvalscy, 2026-12-22 12:55:00 1 h ago"],
  [
    "each of them",
    [cy, bo],
    2,
    "Approvals2 of 2 approvalscy, 2026-12-22 12:55:00 1 h agobo, 2026-12-22 13:55:00 5 min ago",
  ],
  ["that none are needed", [], 0, "ApprovalsNone needed"],
  ["nothing while someone still has to be the first, as the state tells", [], 2, ""],
])("the approvals of a change show %s", (_, approvals, needs, want) => {
  renderWith(<Facts facts={[approvalsFact(approvals, needs)]} />);
  expect(textOf(document.body)).toBe(want);
});

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { screen, within } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import { ProblemError } from "../api/errors";
import { inMinutes } from "../test/browser";
import { healthOf, replicaOf } from "../test/data";
import { renderWith, rowsOf, textOf } from "../test/render";
import { Led } from "./Findings";
import { Health } from "./Replicas";

test("the replicas' health shows each with its role, state, version and last report", () => {
  const pending = { serverId: "control-d", membership: "pending", leader: false } as const;
  const health = healthOf([
    "a",
    replicaOf("b", { configMatches: false, lastReport: inMinutes(-1) }),
    replicaOf("c", { membership: "non-voter", reporting: false, lastReport: inMinutes(-120) }),
    { ...pending, reporting: false, configMatches: false },
  ]);
  renderWith(<Health health={health} />);
  expect(rowsOf(screen.getByRole("table", { name: "Replicas" }))).toEqual([
    ["control-a", "Leader", "Reporting", "0.2.0", "The leader's", "just now"],
    ["control-b", "Voter", "Reporting", "0.2.0", "Differs", "1 min ago"],
    ["control-c", "Catching up", "Silent", "0.2.0", "The leader's", "2 h ago"],
    ["control-d", "Joining", "Silent", "Unknown", "Unknown", "None"],
  ]);
  const findings = within(screen.getByRole("list")).getAllByRole("listitem");
  expect(findings.map(textOf)).toContain("2 replicas not voting yet.");
});

test("an answer of the leader gives way to the fact that no replica leads", () => {
  const live = { data: "old", at: 0, busy: false, refresh: vi.fn(), settle: vi.fn() };
  const problem = { title: "x", status: 503, requestId: "r" };
  const leaderless = new ProblemError({ ...problem, code: "RZ-CP-004" });
  renderWith(
    <Led what="the replicas" live={{ ...live, error: leaderless }}>
      {(data) => <p>{data}</p>}
    </Led>,
  );
  expect(textOf(document.body)).toMatch(/^No replica leads, so nobody can sign in/);
  renderWith(
    <Led what="the replicas" live={{ ...live, error: undefined }}>
      {(data) => <p>{data}</p>}
    </Led>,
  );
  screen.getByText("old");
});

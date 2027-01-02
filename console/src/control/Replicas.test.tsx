// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render, screen, within } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import { ProblemError } from "../api/errors";
import { inMinutes } from "../test/browser";
import { healthOf, relayOf, replicaOf } from "../test/data";
import { renderWith, rowsOf, textOf } from "../test/render";
import { localText } from "../ui/timeText";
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

test("the relays stand apart from the replicas, each with its Clusters", () => {
  const silent = { reporting: false, lastReport: inMinutes(-120) };
  const health = healthOf([
    "a",
    relayOf("eu", { clusters: ["prod-eu", "shop-eu"] }),
    relayOf("us", { ...silent, clusters: ["prod-us"] }),
  ]);
  renderWith(<Health health={health} />);
  expect(rowsOf(screen.getByRole("table", { name: "Replicas" }))).toHaveLength(1);
  expect(rowsOf(screen.getByRole("table", { name: "Regional relays" }))).toEqual([
    ["relay-eu", "prod-eu, shop-eu", "Reporting", "0.2.0", "just now"],
    ["relay-us", "prod-us", "Silent", "0.2.0", "2 h ago"],
  ]);
});

test("the replicas' health means nothing of now once the leader is lost", () => {
  renderWith(<Health health={healthOf(["a", "b"])} stale />);
  expect(rowsOf(screen.getByRole("table", { name: "Replicas" }))).toHaveLength(2);
  expect(screen.queryByText(/voters report/)).toBeNull();
  expect(screen.queryByRole("table", { name: "Regional relays" })).toBeNull();
});

describe("an answer of the leader", () => {
  const live = { busy: false, refresh: vi.fn(), settle: vi.fn() };
  const problem = { title: "x", status: 503, requestId: "r" };
  const leaderless = new ProblemError({ ...problem, code: "RZ-CP-004" });
  const at = Date.now();
  const lost =
    "No replica leads, so nobody can sign in and nothing can be changed until a majority of the voters is back, or the PostgreSQL database if that holds the Control Store. Nodes keep serving their active Revisions.";

  test.each([
    ["is there while one leads", { data: "old", at, error: undefined }, false, "old, false"],
    [
      "stays with its time once none leads",
      { data: "old", at, error: leaderless },
      false,
      `${lost} What follows is from ${localText(at)}.old, true`,
    ],
    [
      "gives way to the fact that none leads before there was one",
      { data: undefined, at: undefined, error: leaderless },
      false,
      lost,
    ],
    [
      "stays with its time where the screen tells of it elsewhere",
      { data: "old", at, error: leaderless },
      true,
      `From ${localText(at)}, as no replica leads now.old, true`,
    ],
    [
      "is not known where the screen tells of it elsewhere",
      { data: undefined, at: undefined, error: leaderless },
      true,
      "Not known while no replica leads.",
    ],
  ])("%s", (_, state, brief, want) => {
    renderWith(
      <Led what="the replicas" live={{ ...live, ...state }} brief={brief}>
        {(data, stale) => (
          <p>
            {data}, {String(stale)}
          </p>
        )}
      </Led>,
    );
    expect(textOf(document.body)).toBe(want);
    expect(screen.queryAllByRole("alert")).toHaveLength(state.error === undefined || brief ? 0 : 1);
  });

  test("keeps what is open in it while another replica takes over", () => {
    const answer = (error: Error | undefined) => (
      <Led what="the replicas" live={{ ...live, data: "old", at, error }}>
        {(data) => <input aria-label={data} />}
      </Led>
    );
    const { rerender } = render(answer(undefined));
    const field = screen.getByLabelText("old");
    rerender(answer(leaderless));
    screen.getByRole("alert");
    expect(screen.getByLabelText("old")).toBe(field);
    rerender(answer(undefined));
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.getByLabelText("old")).toBe(field);
  });
});

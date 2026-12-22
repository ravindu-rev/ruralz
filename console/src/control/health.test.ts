// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import { ProblemError, UnreachableError } from "../api/errors";
import type { ReplicaHealth } from "../api/schema.gen";
import { healthOf, replicaOf } from "../test/data";
import { countText, findingsOf, isLeaderless } from "./health";

describe("the findings of the replicas' health", () => {
  const silent = { reporting: false, configMatches: false };
  test.each<[string, ReplicaHealth, [string, string][]]>([
    [
      "all well",
      healthOf(["a", "b", "c"]),
      [["ok", "All 3 voters report to the leader with its process configuration."]],
    ],
    [
      "one voter of three is silent",
      healthOf(["a", "b", replicaOf("c", silent)]),
      [["warn", "2 of 3 voters report to the leader. Losing one more stops every change."]],
    ],
    [
      "one voter of five is silent",
      healthOf(["a", "b", "c", "d", replicaOf("e", silent)]),
      [["warn", "4 of 5 voters report to the leader. Losing 2 more stops every change."]],
    ],
    [
      "fewer voters report than a change needs",
      healthOf(["a", replicaOf("b", silent), replicaOf("c", silent)]),
      [["bad", "1 of 3 voters report to the leader, fewer than the 2 that a change needs."]],
    ],
    [
      "the restore hold is on",
      healthOf(["a", "b", "c"], { hold: { since: "2026-12-22T13:00:00Z", reason: "restore" } }),
      [["warn", "The restore hold is on: nothing new reaches a Node until an admin confirms it."]],
    ],
    [
      "a replica has another process configuration",
      healthOf(["a", "b", replicaOf("c", { configMatches: false })]),
      [["warn", "1 replica with another process configuration than the leader's."]],
    ],
    [
      "an upgrade is on its way",
      healthOf(["a", "b", replicaOf("c", { binaryVersion: "0.3.0" })]),
      [["info", "The replicas run 0.2.0 and 0.3.0, as during an upgrade."]],
    ],
    [
      "two replicas are joining",
      healthOf([
        "a",
        "b",
        "c",
        replicaOf("d", { membership: "pending" }),
        replicaOf("e", { membership: "non-voter" }),
      ]),
      [["info", "2 replicas not voting yet."]],
    ],
    [
      "there is one voter",
      healthOf(["a"]),
      [["info", "One voter runs Ruralz Control, so nothing can be changed while it is down."]],
    ],
    [
      "several at once, the most pressing first",
      healthOf(["a", "b", replicaOf("c", { ...silent, binaryVersion: "0.3.0" })], {
        hold: { since: "2026-12-22T13:00:00Z", reason: "restore" },
      }),
      [
        ["warn", "2 of 3 voters report to the leader. Losing one more stops every change."],
        ["warn", "The restore hold is on: nothing new reaches a Node until an admin confirms it."],
        ["info", "The replicas run 0.2.0 and 0.3.0, as during an upgrade."],
      ],
    ],
  ])("%s", (_, health, want) => {
    expect(findingsOf(health).map(({ tone, text }) => [tone, text])).toEqual(want);
  });
});

test("only RZ-CP-004 means that no replica leads", () => {
  const refused = (code: string) =>
    new ProblemError({ title: "x", status: 503, code, requestId: "r" });
  expect(isLeaderless(refused("RZ-CP-004"))).toBe(true);
  expect(isLeaderless(refused("RZ-CP-010"))).toBe(false);
  expect(isLeaderless(new UnreachableError("gone"))).toBe(false);
  expect(isLeaderless(undefined)).toBe(false);
});

test("a count has its noun", () => {
  expect(countText(1, "replica")).toBe("1 replica");
  expect(countText(0, "replica")).toBe("0 replicas");
});

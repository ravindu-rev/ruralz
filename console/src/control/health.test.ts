// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import { ProblemError, UnreachableError } from "../api/errors";
import type { ReplicaHealth } from "../api/schema.gen";
import { healthOf, relayOf, replicaOf } from "../test/data";
import { findingsOf, isLeaderless } from "./health";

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
      "relays report, which count for no majority and have a configuration of their own",
      healthOf(["a", "b", "c", relayOf("eu"), relayOf("us")]),
      [
        ["ok", "All 3 voters report to the leader with its process configuration."],
        ["ok", "2 regional relays report to the leader."],
      ],
    ],
    [
      "a relay is silent",
      healthOf(["a", "b", "c", relayOf("eu"), relayOf("us", { reporting: false })]),
      [
        [
          "warn",
          "1 regional relay does not report to the leader. Nodes that have no other address keep serving their active Revisions, but may get no new one.",
        ],
      ],
    ],
    [
      "the relays are upgraded after the replicas",
      healthOf(["a", "b", "c", relayOf("eu", { binaryVersion: "0.1.0" })]),
      [["info", "The replicas and relays run 0.1.0 and 0.2.0, as during an upgrade."]],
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

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { ProblemError } from "../api/errors";
import type { ReplicaHealth } from "../api/schema.gen";
import type { Tone } from "../ui/Badge";
import { countText } from "../ui/count";

/** One thing the replicas' health says, for the operator. */
export interface Finding {
  readonly tone: Tone;
  readonly text: string;
}

/** One process of Ruralz Control as the replicas' health shows it. */
export type HealthReplica = ReplicaHealth["replicas"][number];

/** Reports whether it is a regional relay, which is no member and counts for no majority. */
export function isRelay({ membership }: Pick<HealthReplica, "membership">): boolean {
  return membership === "relay";
}

/** Reports whether no replica leads, the state in which Ruralz Control changes nothing. */
export function isLeaderless(error: Error | undefined): boolean {
  return error instanceof ProblemError && error.code === "RZ-CP-004";
}

/** What a deployment without a leader means. */
export const leaderless: Finding = {
  tone: "bad",
  text: "No replica leads, so nobody can sign in and nothing can be changed until a majority of the voters is back, or the PostgreSQL database if that holds the Control Store. Nodes keep serving their active Revisions.",
};

/** Returns what the replicas' health means, the most pressing first. */
export function findingsOf(health: ReplicaHealth): readonly Finding[] {
  const { voters, majority, reporting, hold } = health;
  const replicas = health.replicas.filter((one) => !isRelay(one));
  const relays = health.replicas.filter(isRelay);
  const findings: Finding[] = [];
  if (reporting < majority) {
    findings.push({
      tone: "bad",
      text: `${reporting} of ${voters} voters report to the leader, fewer than the ${majority} that a change needs.`,
    });
  } else if (reporting < voters) {
    const spare = reporting - majority;
    findings.push({
      tone: "warn",
      text: `${reporting} of ${voters} voters report to the leader. Losing ${spare === 0 ? "one" : spare + 1} more stops every change.`,
    });
  }
  if (hold !== undefined) {
    findings.push({
      tone: "warn",
      text: "The restore hold is on: nothing new reaches a Node until an admin confirms it.",
    });
  }
  const silent = relays.filter((relay) => !relay.reporting).length;
  if (silent > 0) {
    const count = countText(silent, "regional relay does", "regional relays do");
    findings.push({
      tone: "warn",
      text: `${count} not report to the leader. Nodes that have no other address keep serving their active Revisions, but may get no new one.`,
    });
  }
  const differing = replicas.filter(
    (replica) => replica.reporting && replica.configMatches !== true,
  );
  if (differing.length > 0) {
    findings.push({
      tone: "warn",
      text: `${countText(differing.length, "replica")} with another process configuration than the leader's.`,
    });
  }
  const versions = new Set(health.replicas.flatMap(({ binaryVersion }) => binaryVersion ?? []));
  if (versions.size > 1) {
    findings.push({
      tone: "info",
      text: `The replicas ${relays.length > 0 ? "and relays " : ""}run ${[...versions].sort().join(" and ")}, as during an upgrade.`,
    });
  }
  const joining = replicas.filter(({ membership }) => membership !== "voter").length;
  if (joining > 0) {
    findings.push({ tone: "info", text: `${countText(joining, "replica")} not voting yet.` });
  }
  if (voters === 1) {
    findings.push({
      tone: "info",
      text: "One voter runs Ruralz Control, so nothing can be changed while it is down.",
    });
  }
  if (findings.length === 0) {
    findings.push({
      tone: "ok",
      text: `All ${voters} voters report to the leader with its process configuration.`,
    });
    if (relays.length > 0) {
      findings.push({
        tone: "ok",
        text: `${countText(relays.length, "regional relay reports", "regional relays report")} to the leader.`,
      });
    }
  }
  return findings;
}

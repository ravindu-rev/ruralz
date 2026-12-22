// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { ProblemError } from "../api/errors";
import type { ReplicaHealth } from "../api/schema.gen";
import type { Tone } from "../ui/Badge";

/** How often what a screen shows of the replicas is read again, in milliseconds (target). */
export const healthEvery = 10_000;

/** One thing the replicas' health says, for the operator. */
export interface Finding {
  readonly tone: Tone;
  readonly text: string;
}

/** Reports whether no replica leads, the state in which Ruralz Control changes nothing. */
export function isLeaderless(error: Error | undefined): boolean {
  return error instanceof ProblemError && error.code === "RZ-CP-004";
}

/** What a deployment without a leader means. */
export const leaderless: Finding = {
  tone: "bad",
  text: "No replica leads, so nobody can sign in and nothing can be changed until a majority of the voters is back. Nodes keep serving their active Revisions.",
};

/** Returns what the replicas' health means, the most pressing first. */
export function findingsOf(health: ReplicaHealth): readonly Finding[] {
  const { voters, majority, reporting, replicas, hold } = health;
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
  const differing = replicas.filter((replica) => replica.reporting && !replica.configMatches);
  if (differing.length > 0) {
    findings.push({
      tone: "warn",
      text: `${countText(differing.length, "replica")} with another process configuration than the leader's.`,
    });
  }
  const versions = new Set(replicas.flatMap(({ binaryVersion }) => binaryVersion ?? []));
  if (versions.size > 1) {
    findings.push({
      tone: "info",
      text: `The replicas run ${[...versions].sort().join(" and ")}, as during an upgrade.`,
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
  }
  return findings;
}

/** Returns a count with its noun, such as "1 replica" or "2 replicas". */
export function countText(count: number, noun: string): string {
  return `${count} ${noun}${count === 1 ? "" : "s"}`;
}

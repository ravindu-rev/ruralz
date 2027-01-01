// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Grant, ReplicaHealth, Role } from "../api/schema.gen";
import type { HealthReplica } from "../control/health";
import { inMinutes } from "./browser";

/** Returns a role bound globally. */
export function global(role: Role): Grant {
  return { role, scope: { kind: "global" } };
}

/** Returns a voter that is well, with what a test changes of it. */
export function replicaOf(name: string, change: Partial<HealthReplica> = {}): HealthReplica {
  return {
    serverId: `control-${name}`,
    membership: "voter",
    leader: false,
    reporting: true,
    binaryVersion: "0.2.0",
    configMatches: true,
    lastReport: inMinutes(0),
    ...change,
  };
}

/** Returns a regional relay that is well, with what a test changes of it. */
export function relayOf(name: string, change: Partial<HealthReplica> = {}): HealthReplica {
  return {
    serverId: `relay-${name}`,
    membership: "relay",
    clusters: ["prod-eu"],
    leader: false,
    reporting: true,
    binaryVersion: "0.2.0",
    lastReport: inMinutes(0),
    ...change,
  };
}

/** Returns the health of some replicas, the first of which leads; a name stands for one that is well. */
export function healthOf(
  replicas: readonly (string | HealthReplica)[],
  change: Partial<ReplicaHealth> = {},
): ReplicaHealth {
  const all = replicas.map((one, index) => ({
    ...(typeof one === "string" ? replicaOf(one) : one),
    leader: index === 0,
  }));
  const voters = all.filter(({ membership }) => membership === "voter");
  return {
    version: "0.2",
    voters: voters.length,
    majority: Math.floor(voters.length / 2) + 1,
    reporting: voters.filter(({ reporting }) => reporting).length,
    replicas: all,
    ...change,
  };
}

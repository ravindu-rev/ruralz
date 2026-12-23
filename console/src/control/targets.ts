// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ClusterDetail, Principal } from "../api/schema.gen";
import { refusal } from "../app/permissions";

/** A Revision that a Cluster completed before, to which it may return. */
export type Target = ClusterDetail["targets"][number];

/**
 * Returns why a user may not return a Cluster to one of its targets, by their roles or as the
 * Cluster stands, or undefined. hold is why nothing new may be delivered at all.
 */
export function revertRefusal(
  cluster: ClusterDetail,
  target: Target,
  principal: Principal,
  hold: string | undefined,
): string | undefined {
  const { name, environment, promoted, rollout, targets } = cluster;
  const refused = refusal(principal, "rollouts.start", { cluster: name, environment }) ?? hold;
  if (refused !== undefined) {
    return refused;
  }
  if (rollout !== undefined) {
    return `Rollout ${rollout.id} is under way: one at a time.`;
  }
  if (target.tombstoned) {
    return "It holds a revoked API key hash, which is never delivered again.";
  }
  return target.digest === targets[0]?.digest && target.digest === promoted
    ? "The Cluster serves it already."
    : undefined;
}

/**
 * Reports whether a return to a target certainly waits for another approver: it is older than the
 * one that the served Revision replaced.
 */
export function isOlder({ targets }: ClusterDetail, target: Target): boolean {
  return targets.findIndex(({ digest }) => digest === target.digest) > 1;
}

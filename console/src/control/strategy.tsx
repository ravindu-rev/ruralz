// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { printable } from "../api/path";
import type { ClusterRollout, RolloutStrategy } from "../api/schema.gen";
import type { Fact } from "../ui/Facts";

/** What each Rollout strategy is called. */
export const strategies: Readonly<Record<RolloutStrategy, string>> = {
  canary: "Canary",
  "all-at-once": "All at once",
};

/**
 * What a Cluster's spec.rollout leaves out (docs/architecture/02-configuration-model.md,
 * "Cluster").
 */
const defaults = { percent: 10, bake: "15m" } as const;

/** Returns how a Rollout goes through a Cluster, by the strategy in effect and its spec.rollout. */
export function strategyFacts(
  strategy: RolloutStrategy,
  { canary = {}, autoRollback = true, gates = [] }: ClusterRollout = {},
): readonly Fact[] {
  const { percent = defaults.percent, bake = defaults.bake } = canary;
  return [
    {
      name: "Strategy",
      value:
        strategy === "canary"
          ? `${strategies.canary}: ${percent}% of the Nodes for ${bake}, then the others in batches`
          : strategies["all-at-once"],
    },
    {
      name: "When it fails",
      value: autoRollback ? "It rolls back by itself" : "It pauses for an operator",
    },
    {
      name: "External gates",
      value: gates.length > 0 && (
        <ul className="lines">
          {gates.map(({ name, prometheus: { query }, threshold: { max, min }, interval }) => (
            <li key={name}>
              {printable(name)}: <code>{printable(query)}</code>{" "}
              {max === undefined ? `at least ${min ?? 0}` : `at most ${max}`}, every {interval}
            </li>
          ))}
        </ul>
      ),
    },
  ];
}

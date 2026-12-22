// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Cluster, Rollout } from "../../api/schema.gen";
import { useAll } from "../../app/pages";
import { liveEvery } from "../../app/resource";
import { ConditionsSummary, toneOf } from "../../control/Conditions";
import { clustersOf } from "../../control/choose";
import { ClusterName, EnvironmentName } from "../../control/names";
import { isLeaderless } from "../../control/health";
import { toRollouts } from "../../control/places";
import { nodesText } from "../../control/nodes";
import { RolloutsTable } from "../../control/RolloutsTable";
import { standingOf } from "../../control/rollouts";
import { Badge, type Tone } from "../../ui/Badge";
import { countText, numberText } from "../../ui/count";
import { Table, useMore } from "../../ui/Table";
import { Part, rowsInBrief } from "./Part";

/** Sums up the Clusters and their Rollouts under way, of which each has one at most. */
export function Fleet() {
  const live = useAll("clusters.list", {}, clustersOf, liveEvery);
  return (
    <>
      <Part
        title="Clusters"
        what="the Clusters"
        live={live}
        full={{ to: "/clusters", text: "All Clusters" }}
      >
        {(clusters) => <Clusters clusters={clusters} />}
      </Part>
      {/* The part above tells why there are none, once for both. */}
      {live.data !== undefined && !isLeaderless(live.error) && (
        <Part
          title="Rollouts under way"
          what="the Rollouts"
          live={{ ...live, error: undefined }}
          full={{ to: toRollouts({}), text: "All Rollouts" }}
        >
          {(clusters) => <UnderWay clusters={clusters} />}
        </Part>
      )}
    </>
  );
}

/** What an operator looks at first. */
const pressing: readonly Tone[] = ["bad", "warn"];

/** Reports whether a Cluster that completed a Rollout has no Node connected anymore. */
function isDeserted({ connected, promoted }: Cluster): boolean {
  return connected === 0 && promoted !== undefined;
}

/** Reports whether a change of a Cluster was refused or stopped, or its Nodes are gone. */
export function needsLook(cluster: Cluster): boolean {
  return (
    isDeserted(cluster) ||
    cluster.conditions.some((condition) => pressing.includes(toneOf(condition)))
  );
}

/** How many Clusters there are, and those among them that need a look. */
function Clusters({ clusters }: { clusters: readonly Cluster[] }) {
  const open = clusters.filter(needsLook);
  const { shown, more } = useMore(open, rowsInBrief);
  if (clusters.length === 0) {
    return <p className="empty">No Cluster is defined, or your roles cover none.</p>;
  }
  const connected = clusters.reduce((sum, cluster) => sum + cluster.connected, 0);
  return (
    <>
      <p>
        {countText(clusters.length, "Cluster")} with {countText(connected, "connected Node")}.{" "}
        {open.length === 0
          ? "No change was refused or stopped, and no Cluster lost all of its Nodes."
          : `${numberText(open.length)} to look at:`}
      </p>
      {open.length > 0 && (
        <Table
          caption="Clusters to look at"
          rows={shown}
          rowKey={({ name }) => name}
          empty=""
          columns={[
            {
              name: "Cluster",
              names: true,
              cell: ({ name, environment }) => (
                <ClusterName name={name} environment={environment} />
              ),
            },
            {
              name: "Environment",
              cell: ({ environment }) => <EnvironmentName name={environment} />,
            },
            {
              name: "Newest change",
              cell: ({ conditions }) => <ConditionsSummary conditions={conditions} />,
            },
            {
              name: "Nodes",
              cell: (cluster) =>
                isDeserted(cluster) ? (
                  <Badge tone="bad">No Node connected</Badge>
                ) : (
                  nodesText(cluster)
                ),
            },
          ]}
        />
      )}
      {more}
    </>
  );
}

/** Returns the Rollouts under way, those that wait for a person or go back first, then the newest. */
export function underWay(clusters: readonly Cluster[]): readonly Rollout[] {
  const calm = (rollout: Rollout) => (pressing.includes(standingOf(rollout).tone) ? 0 : 1);
  return clusters
    .flatMap(({ rollout }) => (rollout === undefined ? [] : [rollout]))
    .toSorted((a, b) => calm(a) - calm(b) || (a.id < b.id ? 1 : -1));
}

function UnderWay({ clusters }: { clusters: readonly Cluster[] }) {
  const { shown, more } = useMore(underWay(clusters), rowsInBrief);
  return (
    <>
      <RolloutsTable
        caption="Rollouts under way"
        rollouts={shown}
        empty="No Rollout is under way."
      />
      {more}
    </>
  );
}

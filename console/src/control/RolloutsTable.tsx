// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Rollout } from "../api/schema.gen";
import { countText, numberText } from "../ui/count";
import { Table, type Column } from "../ui/Table";
import { Time } from "../ui/Time";
import { ClusterName, RevisionName, RolloutName } from "./names";
import { RolloutStanding } from "./Standing";
import { SourceName } from "./source";

/** Returns how far a Rollout came through its plan. */
export function progressText({ nodes, batches, dispatched }: Rollout): string {
  return batches === 0
    ? "No plan yet"
    : `${dispatched} of ${countText(batches, "batch", "batches")}, ${countText(nodes, "Node")}`;
}

interface RolloutsTableProps {
  readonly caption: string;
  readonly rollouts: readonly Rollout[];
  /** What to say when there is none. */
  readonly empty: string;
  /** Whether all are of one Cluster, which then goes without saying. */
  readonly single?: boolean;
}

/** Rollouts, newest first, each with what it delivers and where it stands. */
export function RolloutsTable({ caption, rollouts, empty, single = false }: RolloutsTableProps) {
  const cluster: Column<Rollout> = {
    name: "Cluster",
    cell: (one) => <ClusterName name={one.cluster} environment={one.environment} />,
  };
  return (
    <Table
      caption={caption}
      rows={rollouts}
      rowKey={({ id }) => id}
      empty={empty}
      room={single ? 80 : 88}
      columns={[
        {
          name: "Rollout",
          names: true,
          cell: (one) => (
            <RolloutName id={one.id} environment={one.environment} cluster={one.cluster} />
          ),
        },
        ...(single ? [] : [cluster]),
        {
          name: "Delivers",
          cell: ({ digest, environment, source }) => (
            <>
              <RevisionName digest={digest} environment={environment} />
              <p className="hint">
                <SourceName source={source} />
              </p>
            </>
          ),
        },
        { name: "State", cell: (rollout) => <RolloutStanding rollout={rollout} /> },
        { name: "Progress", cell: progressText },
        { name: "Updated", cell: ({ updatedAt }) => <Time value={updatedAt} /> },
      ]}
    />
  );
}

/** Returns how many of a Cluster's Nodes hold a Control Stream, of as many as it is told to have. */
export function nodesText({
  connected,
  nodeCount,
}: {
  connected: number;
  nodeCount?: number;
}): string {
  return nodeCount === undefined
    ? `${numberText(connected)} connected, their number is withheld`
    : `${numberText(connected)} of ${numberText(nodeCount)} connected`;
}

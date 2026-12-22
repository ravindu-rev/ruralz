// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Rollout } from "../api/schema.gen";
import { countText } from "../ui/count";
import { Table, type Column } from "../ui/Table";
import { Time } from "../ui/Time";
import { ClusterName, RevisionName, RolloutName } from "./names";
import { RolloutStanding } from "./Standing";
import { SourceName } from "./source";

/** How far a Rollout came through its plan. */
export function Progress({ rollout: { nodes, batches, dispatched } }: { rollout: Rollout }) {
  return batches === 0 ? (
    "No plan yet"
  ) : (
    <>
      <span className="whole">
        {dispatched} of {countText(batches, "batch", "batches")},
      </span>{" "}
      <span className="whole">{countText(nodes, "Node")}</span>
    </>
  );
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
      room={single ? 72 : 78}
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
        { name: "Progress", cell: (rollout) => <Progress rollout={rollout} /> },
        { name: "Updated", cell: ({ updatedAt }) => <Time value={updatedAt} /> },
      ]}
    />
  );
}

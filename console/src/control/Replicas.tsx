// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import type { ReplicaHealth } from "../api/schema.gen";
import { Badge } from "../ui/Badge";
import { Table } from "../ui/Table";
import { RelativeTime } from "../ui/Time";
import { Findings } from "./Findings";
import { findingsOf } from "./health";

/** One replica as the replicas' health shows it. */
export type HealthReplica = ReplicaHealth["replicas"][number];

/** The words for a replica's place in the Control Store. */
const memberships: Readonly<Record<HealthReplica["membership"], string>> = {
  voter: "Voter",
  "non-voter": "Catching up",
  pending: "Joining",
};

interface HealthProps {
  readonly health: ReplicaHealth;
  /** Whether the leader was lost since, so that the health means nothing of now. */
  readonly stale?: boolean;
  /** What a user who operates the replicas sees of one on request. */
  readonly details?: (replica: HealthReplica) => ReactNode;
  /** The buttons that act on a replica. */
  readonly actions?: (replica: HealthReplica) => ReactNode;
}

/** The replicas of Ruralz Control, and what their health means. */
export function Health({ health, stale = false, details, actions }: HealthProps) {
  return (
    <>
      {!stale && <Findings findings={findingsOf(health)} />}
      <Table
        caption="Replicas"
        rows={health.replicas}
        rowKey={({ serverId }) => serverId}
        empty="No replica is a member."
        room={actions === undefined ? 58 : 76}
        columns={[
          { name: "Replica", names: true, cell: ({ serverId }) => <code>{serverId}</code> },
          {
            name: "Role",
            cell: ({ leader, membership }) =>
              leader ? (
                <Badge tone="info">Leader</Badge>
              ) : (
                <Badge tone="neutral">{memberships[membership]}</Badge>
              ),
          },
          {
            name: "State",
            cell: ({ reporting }) =>
              reporting ? <Badge tone="ok">Reporting</Badge> : <Badge tone="bad">Silent</Badge>,
          },
          { name: "Version", cell: ({ binaryVersion }) => binaryVersion ?? "Unknown" },
          {
            name: "Configuration",
            cell: ({ configMatches, lastReport }) => {
              if (lastReport === undefined) {
                return "Unknown";
              }
              return configMatches ? "The leader's" : <Badge tone="warn">Differs</Badge>;
            },
          },
          {
            name: "Last report",
            cell: ({ lastReport }) =>
              lastReport === undefined ? "None" : <RelativeTime value={lastReport} />,
          },
        ]}
        {...(details !== undefined && { details })}
        {...(actions !== undefined && { actions })}
      />
    </>
  );
}

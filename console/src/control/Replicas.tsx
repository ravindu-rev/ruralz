// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import type { ReplicaHealth } from "../api/schema.gen";
import { Badge } from "../ui/Badge";
import { Table, type Column } from "../ui/Table";
import { RelativeTime } from "../ui/Time";
import { Findings } from "./Findings";
import { findingsOf, isRelay, type HealthReplica } from "./health";

/** The words for a replica's place in the Control Store, in which a relay has none. */
const memberships: Readonly<Record<HealthReplica["membership"], string>> = {
  voter: "Voter",
  "non-voter": "Catching up",
  pending: "Joining",
  relay: "Regional relay",
};

/** The columns that a replica and a relay share. */
const state: Column<HealthReplica> = {
  name: "State",
  cell: ({ reporting }) =>
    reporting ? <Badge tone="ok">Reporting</Badge> : <Badge tone="bad">Silent</Badge>,
};
const version: Column<HealthReplica> = {
  name: "Version",
  cell: ({ binaryVersion }) => binaryVersion ?? "Unknown",
};
const report: Column<HealthReplica> = {
  name: "Last report",
  cell: ({ lastReport }) =>
    lastReport === undefined ? "None" : <RelativeTime value={lastReport} />,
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

/** The replicas of Ruralz Control and, apart from them, its regional relays, and what their health means. */
export function Health({ health, stale = false, details, actions }: HealthProps) {
  const relays = health.replicas.filter(isRelay);
  const room = actions === undefined ? 58 : 76;
  const more = {
    ...(details !== undefined && { details }),
    ...(actions !== undefined && { actions }),
  };
  return (
    <>
      {!stale && <Findings findings={findingsOf(health)} />}
      <Table
        caption="Replicas"
        rows={health.replicas.filter((one) => !isRelay(one))}
        rowKey={({ serverId }) => serverId}
        empty="No replica is a member."
        room={room}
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
          state,
          version,
          {
            name: "Configuration",
            cell: ({ configMatches, lastReport }) => {
              if (lastReport === undefined) {
                return "Unknown";
              }
              return configMatches === true ? "The leader's" : <Badge tone="warn">Differs</Badge>;
            },
          },
          report,
        ]}
        {...more}
      />
      {relays.length > 0 && (
        <Table
          caption="Regional relays"
          rows={relays}
          rowKey={({ serverId }) => serverId}
          empty=""
          room={room}
          columns={[
            { name: "Relay", names: true, cell: ({ serverId }) => <code>{serverId}</code> },
            { name: "Clusters", cell: ({ clusters = [] }) => clusters.join(", ") },
            state,
            version,
            report,
          ]}
          {...more}
        />
      )}
    </>
  );
}

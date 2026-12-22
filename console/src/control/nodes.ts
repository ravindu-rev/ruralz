// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Node, NodeState, NodeStatus, RolloutDetail } from "../api/schema.gen";
import type { State } from "../ui/Badge";
import { numberText } from "../ui/count";

type Member = RolloutDetail["outstanding"][number];

/** What each state of a Node is called and what it means for it. */
export const nodeStates: Readonly<
  Record<NodeState, { readonly state: State; readonly means: string }>
> = {
  revoked: {
    state: { tone: "neutral", text: "Revoked" },
    means: "Its connections are refused for good.",
  },
  expired: {
    state: { tone: "warn", text: "Expired" },
    means:
      "It has to enroll again: its certificate expired, a restore refuses it, or its Cluster moved to another Environment.",
  },
  quarantined: {
    state: { tone: "bad", text: "Quarantined" },
    means:
      "It keeps what it runs and receives no assignment, until the next one of its Cluster or a re-delivery.",
  },
  disconnected: {
    state: { tone: "warn", text: "Disconnected" },
    means: "No replica holds a connection of it. It keeps serving what it runs if it is up.",
  },
  lagging: {
    state: { tone: "warn", text: "Lagging" },
    means: "It answered neither its assignment nor the retries.",
  },
  connected: {
    state: { tone: "ok", text: "Connected" },
    means: "A replica holds its connection.",
  },
};

/** How far the assignment of a Node got. */
export const deliveries: Readonly<Record<NodeStatus["delivery"], State>> = {
  settled: { tone: "ok", text: "Settled" },
  pending: { tone: "info", text: "Waits to be sent" },
  sent: { tone: "info", text: "Sent, the answer is awaited" },
  lagging: { tone: "warn", text: "Not answered, nor its retries" },
};

/** What each place of a Node in a Rollout is called. */
export const memberStates: Readonly<Record<Member["state"], State>> = {
  queued: { tone: "neutral", text: "Queued" },
  waiting: { tone: "info", text: "Waiting" },
  ack: { tone: "ok", text: "ACK" },
  nack: { tone: "bad", text: "NACK" },
  lagging: { tone: "warn", text: "Lagging" },
  quarantined: { tone: "bad", text: "Quarantined" },
  absent: { tone: "neutral", text: "Absent" },
  returned: { tone: "ok", text: "Returned" },
};

/** What Ruralz Control quarantines a Node for, where it says no more about it. */
const found: Readonly<
  Record<Exclude<NonNullable<Node["quarantine"]>["reason"], "operator">, string>
> = {
  lagging: "it answered neither the assignment nor its retries",
  nack: "it refuses the Revision for a reason that does not reproduce",
  unreverted: "it did not return to the previous Revision in time",
  laggard: "it runs another Revision than the assigned one",
  tampering: "its configuration does not match its digest",
};

interface Quarantine {
  readonly reason: NonNullable<Node["quarantine"]>["reason"];
  readonly detail?: string | undefined;
  /** The operator who quarantined the Node, where that is known. */
  readonly by?: string | undefined;
}

/** Returns why a Node is quarantined: what Ruralz Control found, or what the operator said. */
export function quarantineText({ reason, detail, by }: Quarantine): string {
  if (reason === "operator") {
    const who = by === undefined ? "an operator" : `operator ${by}`;
    return `${who} quarantined it${detail === undefined ? "" : `: ${detail}`}`;
  }
  return detail ?? found[reason];
}

interface Readiness {
  readonly connected: boolean;
  readonly ready: boolean;
  readonly draining?: boolean;
}

/** Returns whether a Node holds a Control Stream and serves requests. */
export function readinessText({ connected, ready, draining = false }: Readiness): string {
  if (!connected) {
    return "Not connected";
  }
  if (draining) {
    return "Connected, draining";
  }
  return ready ? "Connected and ready" : "Connected, not ready";
}

/**
 * Returns how many of a Cluster's Nodes hold a Control Stream, of the published Node count, which
 * takes in a new Node only once that stayed for a while.
 */
export function nodesText({
  connected,
  nodeCount,
}: {
  connected: number;
  nodeCount?: number;
}): string {
  if (nodeCount === undefined) {
    return `${numberText(connected)} connected, count not published yet`;
  }
  return connected > nodeCount
    ? `${numberText(connected)} connected, ${numberText(nodeCount)} counted so far`
    : `${numberText(connected)} of ${numberText(nodeCount)} connected`;
}

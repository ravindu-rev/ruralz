// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Node, RolloutDetail } from "../api/schema.gen";
import type { State } from "../ui/Badge";

type Member = RolloutDetail["outstanding"][number];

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
export function quarantineText({ reason, detail, by = "an operator" }: Quarantine): string {
  if (reason === "operator") {
    return `${by} quarantined it${detail === undefined ? "" : `: ${detail}`}`;
  }
  return detail ?? found[reason];
}

/** Returns whether a Node holds a Control Stream and serves requests. */
export function readinessText({
  connected,
  ready,
}: {
  connected: boolean;
  ready: boolean;
}): string {
  if (!connected) {
    return "Not connected";
  }
  return ready ? "Connected and ready" : "Connected, not ready";
}

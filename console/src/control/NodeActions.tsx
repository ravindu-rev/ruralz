// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useAction } from "../app/action";
import { useRefusal } from "../app/context";
import { Button, type Look } from "../ui/Button";
import { Confirm } from "../ui/Confirm";
import { useHoldRefusal } from "./hold";
import { Reasoned } from "./Reasoned";

/** A Node that an operator acts on. */
export interface ActedNode {
  readonly nodeId: string;
  readonly cluster: string;
  readonly environment: string;
  /** Whether it receives no assignment. */
  readonly quarantined: boolean;
}

/** What an operator does about one Node that runs something else than it should. */
export type NodeAction = "redeliver" | "quarantine";

interface NodeButtonsProps {
  readonly node: ActedNode;
  /** How they look: within a row, unless they act on the whole screen. */
  readonly look?: Look;
  readonly onAsk: (action: NodeAction) => void;
}

/** Offers to send a Node its assignment again, which the restore hold refuses, or to hold it back. */
export function NodeButtons({ node, look = "quiet", onAsk }: NodeButtonsProps) {
  const { nodeId, cluster, environment, quarantined } = node;
  const role = useRefusal("drift.act", { cluster, environment });
  const hold = useHoldRefusal();
  return (
    <>
      <Button
        look={look}
        label={`Re-deliver to ${nodeId}`}
        refusal={role ?? hold}
        onClick={() => {
          onAsk("redeliver");
        }}
      >
        Re-deliver
      </Button>
      <Button
        look={look}
        label={`Quarantine ${nodeId}`}
        refusal={role ?? (quarantined ? "The Node is quarantined already." : undefined)}
        onClick={() => {
          onAsk("quarantine");
        }}
      >
        Quarantine
      </Button>
    </>
  );
}

interface NodeDecisionProps {
  readonly action: NodeAction;
  readonly node: ActedNode;
  /** Called with what was done. */
  readonly onDone: (text: string) => void;
  readonly onClose: () => void;
}

/** Asks before an operator's action on a Node and says what comes of it. */
export function NodeDecision({ action, node, onDone, onClose }: NodeDecisionProps) {
  const { nodeId, cluster, quarantined } = node;
  const act = useAction("drift.act", () => {
    onDone(
      action === "redeliver"
        ? `Node ${nodeId} receives its assignment again.`
        : `Node ${nodeId} is quarantined.`,
    );
  });
  switch (action) {
    case "redeliver":
      return (
        <Confirm
          title={`Re-deliver to Node ${nodeId}`}
          action="Re-deliver"
          busy={act.busy}
          error={act.error}
          onConfirm={() => {
            act.run({ body: { nodeId, action } }, `Re-deliver to Node ${nodeId}`);
          }}
          onClose={onClose}
        >
          <p>
            The Node receives what it is assigned in Cluster {cluster} again, as a Snapshot that
            replaces its whole configuration.{quarantined && " This ends its quarantine."}
          </p>
        </Confirm>
      );
    case "quarantine":
      return (
        <Reasoned
          title={`Quarantine Node ${nodeId}`}
          action="Quarantine"
          hint="It stays with the Node and in the audit log."
          busy={act.busy}
          error={act.error}
          onConfirm={(reason) => {
            act.run(
              { body: { nodeId, action, ...(reason !== undefined && { reason }) } },
              `Quarantine Node ${nodeId}`,
            );
          }}
          onClose={onClose}
        >
          <p>
            The Node keeps what it runs and serves with it, but receives no assignment and counts
            toward no Rollout, until the next assignment of Cluster {cluster} or a re-delivery.
          </p>
        </Reasoned>
      );
  }
}

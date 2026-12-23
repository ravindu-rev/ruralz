// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { RolloutDetail } from "../../api/schema.gen";
import { BatchGate } from "../../control/Gates";
import { isReverting } from "../../control/rollouts";
import { numberText, shareText } from "../../ui/count";
import { Section } from "../../ui/Page";
import { Table } from "../../ui/Table";

/** The batches of a Rollout's plan: what their Nodes answered and served, and what the gates say. */
export function Batches({ rollout }: { rollout: RolloutDetail }) {
  const { plan, strategy } = rollout;
  return (
    <Section title="Batches">
      {isReverting(rollout) && (
        <p>
          While the Rollout goes back, waiting are the Nodes that have not returned from its
          Revision.
        </p>
      )}
      <Table
        caption="Batches in the order they are sent"
        rows={plan.map((batch, index) => ({ ...batch, index }))}
        rowKey={({ index }) => String(index)}
        empty=""
        room={74}
        columns={[
          {
            name: "Batch",
            names: true,
            cell: ({ index }) =>
              index === 0 && strategy === "canary" ? "1, the canary" : String(index + 1),
          },
          { name: "Nodes", numeric: true, cell: ({ nodes }) => numberText(nodes) },
          { name: "ACK", numeric: true, cell: ({ acked }) => numberText(acked) },
          { name: "Waiting", numeric: true, cell: ({ waiting }) => numberText(waiting) },
          { name: "Lagging", numeric: true, cell: ({ lagging }) => numberText(lagging) },
          { name: "Requests", numeric: true, cell: ({ requests }) => numberText(requests) },
          {
            name: "5xx",
            numeric: true,
            cell: ({ serverErrors, requests }) => shareText(serverErrors, requests),
          },
          { name: "Rejections", numeric: true, cell: ({ rejections }) => numberText(rejections) },
          {
            name: "Gate",
            cell: ({ index }) => <BatchGate rollout={rollout} batch={index} />,
          },
        ]}
      />
    </Section>
  );
}

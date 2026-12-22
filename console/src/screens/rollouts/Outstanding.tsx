// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { RolloutDetail } from "../../api/schema.gen";
import { NodeName, RevisionName } from "../../control/names";
import { memberStates, quarantineText, readinessText } from "../../control/nodes";
import { Why } from "../../control/Why";
import { StateBadge } from "../../ui/Badge";
import { countText } from "../../ui/count";
import { Section } from "../../ui/Page";
import { Table, useMore } from "../../ui/Table";
import { Time } from "../../ui/Time";

type Member = RolloutDetail["outstanding"][number];

/** The Nodes that keep a Rollout from going on, the worst first. */
export function Outstanding({ rollout }: { rollout: RolloutDetail }) {
  const { cluster, environment, digest, previous, outstanding, outstandingCount } = rollout;
  const { shown, more } = useMore(outstanding);
  if (outstanding.length === 0) {
    return null;
  }
  const left = outstandingCount - outstanding.length;
  // What else a Node runs, its Environment may not hold.
  const recorded = (active: string) => active === digest || active === previous;
  return (
    <Section title="Nodes that hold it back">
      <Table
        caption="Nodes that refused the Revision, lag, are quarantined or did not answer"
        rows={shown}
        rowKey={({ nodeId }) => nodeId}
        empty=""
        room={80}
        columns={[
          {
            name: "Node",
            names: true,
            cell: ({ nodeId }) => (
              <NodeName id={nodeId} environment={environment} cluster={cluster} />
            ),
          },
          {
            name: "Batch",
            cell: ({ batch, late }) => (late === true ? "Late" : String(batch + 1)),
          },
          { name: "State", cell: ({ state }) => <StateBadge state={memberStates[state]} /> },
          { name: "Why", cell: (member) => <Because member={member} /> },
          {
            name: "Runs",
            cell: ({ activeDigest }) =>
              activeDigest === undefined ? (
                <span className="none">No Revision</span>
              ) : (
                <RevisionName
                  digest={activeDigest}
                  environment={recorded(activeDigest) ? environment : undefined}
                />
              ),
          },
          { name: "Connection", cell: readinessText },
          { name: "Since", cell: ({ at }) => at !== undefined && <Time value={at} /> },
        ]}
      />
      {more}
      {left > 0 && <p>And {countText(left, "more Node")}.</p>}
    </Section>
  );
}

function Because({ member: { quarantine, code, detail } }: { member: Member }) {
  const reason = quarantine === undefined ? detail : quarantineText({ reason: quarantine, detail });
  return <Why code={code} reason={reason} />;
}

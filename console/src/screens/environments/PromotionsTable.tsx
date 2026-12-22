// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Promotion } from "../../api/schema.gen";
import { EnvironmentName, PromotionName, RevisionName } from "../../control/names";
import { PromotionStanding } from "../../control/Standing";
import { SourceName } from "../../control/source";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";

interface PromotionsTableProps {
  readonly promotions: readonly Promotion[];
  /** What to say when there is none. */
  readonly empty: string;
}

/** Promotions, newest first, each with what it brings and where it stands. */
export function PromotionsTable({ promotions, empty }: PromotionsTableProps) {
  return (
    <Table
      caption="Promotions, newest first"
      rows={promotions}
      rowKey={({ id }) => id}
      empty={empty}
      room={84}
      columns={[
        {
          name: "Promotion",
          names: true,
          cell: ({ id, environment }) => <PromotionName id={id} environment={environment} />,
        },
        { name: "Brings", cell: (promotion) => <Brought promotion={promotion} /> },
        { name: "Change", cell: ({ source }) => <SourceName source={source} /> },
        { name: "State", cell: (promotion) => <PromotionStanding promotion={promotion} /> },
        { name: "Updated", cell: ({ updatedAt }) => <Time value={updatedAt} /> },
      ]}
    />
  );
}

/** What a promotion brings: a Revision to an Environment, or changes of definitions. */
function Brought({ promotion }: { promotion: Promotion }) {
  const { environment, digest, changes = [] } = promotion;
  if (environment !== undefined && digest !== undefined) {
    return (
      <>
        <RevisionName digest={digest} environment={environment} /> to{" "}
        <EnvironmentName name={environment} />
      </>
    );
  }
  return (
    <ul className="lines">
      {changes.map(({ kind, name, deleted }) => (
        <li key={`${kind}/${name}`}>
          {deleted === true ? "Deletes" : "Defines"} {kind} {name}
        </li>
      ))}
    </ul>
  );
}

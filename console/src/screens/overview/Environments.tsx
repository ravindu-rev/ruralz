// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Environment } from "../../api/schema.gen";
import { useAll } from "../../app/pages";
import { liveEvery } from "../../app/resource";
import { ConditionsSummary } from "../../control/Conditions";
import { ChainedName, OpenPromotions, chainOf } from "../../control/chain";
import { environmentsOf } from "../../control/choose";
import { RevisionName } from "../../control/names";
import { Badge } from "../../ui/Badge";
import { Table, useMore } from "../../ui/Table";
import { Part, rowsInBrief } from "./Part";

/** Sums up what each Environment serves, and what waits before it. */
export function Environments() {
  return (
    <Part
      title="Environments"
      what="the Environments"
      live={useAll("environments.list", {}, environmentsOf, liveEvery)}
      full={{ to: "/environments/chain", text: "The whole promotion chain" }}
    >
      {(environments) => <Serving environments={environments} />}
    </Part>
  );
}

function Serving({ environments }: { environments: readonly Environment[] }) {
  const { shown, more } = useMore(chainOf(environments), rowsInBrief);
  return (
    <>
      <Table
        caption="What each Environment serves"
        rows={shown}
        rowKey={({ environment }) => environment.name}
        empty="No Environment is defined, or your roles cover none."
        columns={[
          { name: "Environment", names: true, cell: (link) => <ChainedName {...link} /> },
          { name: "Serves", cell: ({ environment }) => <Served environment={environment} /> },
          {
            name: "Newest change",
            cell: ({ environment }) => <ConditionsSummary conditions={environment.conditions} />,
          },
          {
            name: "Promotions",
            cell: ({ environment }) => <OpenPromotions environment={environment} />,
          },
        ]}
      />
      {more}
    </>
  );
}

/** The Revision that every Cluster of an Environment completed last, or that they differ. */
function Served({ environment: { name, clusters, mixed } }: { environment: Environment }) {
  const [first] = clusters;
  if (first === undefined) {
    return <span className="none">It has no Cluster</span>;
  }
  if (mixed) {
    return <Badge tone="warn">Mixed</Badge>;
  }
  return first.promoted === undefined ? (
    <span className="none">Nothing yet</span>
  ) : (
    <RevisionName digest={first.promoted} environment={name} />
  );
}

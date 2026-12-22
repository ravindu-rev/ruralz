// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Environment } from "../../api/schema.gen";
import { useAll } from "../../app/pages";
import { liveEvery } from "../../app/resource";
import { ConditionsSummary } from "../../control/Conditions";
import { ChainedName, OpenPromotions, chainOf } from "../../control/chain";
import { environmentsOf } from "../../control/choose";
import { ClusterName, EnvironmentName, RevisionName } from "../../control/names";
import { Badge } from "../../ui/Badge";
import { Loaded } from "../../ui/Loaded";
import { Table } from "../../ui/Table";

/** Every Environment in the order in which a change passes them. */
export function Chain() {
  const live = useAll("environments.list", {}, environmentsOf, liveEvery);
  return (
    <Loaded what="the Environments" live={live}>
      {(environments) => (
        <Table
          caption="Promotion chain"
          rows={chainOf(environments)}
          rowKey={({ environment }) => environment.name}
          empty="No Environment is defined, or your roles cover none."
          room={84}
          columns={[
            {
              name: "Environment",
              names: true,
              cell: (link) => <ChainedName {...link} />,
            },
            {
              name: "Takes changes from",
              cell: ({ environment }) => <Before environment={environment} />,
            },
            {
              name: "Newest Revision",
              cell: ({ environment: { name, revision } }) =>
                revision === undefined ? (
                  <span className="none">None yet</span>
                ) : (
                  <RevisionName digest={revision} environment={name} />
                ),
            },
            {
              name: "Clusters run",
              cell: ({ environment }) => <Clusters environment={environment} />,
            },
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
      )}
    </Loaded>
  );
}

/** Where an Environment's changes come from, and whether they wait for an approval. */
export function Before({ environment: { spec } }: { environment: Environment }) {
  const { promotion } = spec;
  if (promotion === undefined) {
    return "Its source";
  }
  return (
    <>
      <EnvironmentName name={promotion.from} />
      {promotion.requireApproval === true && ", with an approval"}
    </>
  );
}

/** What each Cluster of an Environment completed last, in the order a promotion takes them. */
function Clusters({ environment: { name, clusters, mixed } }: { environment: Environment }) {
  if (clusters.length === 0) {
    return <span className="none">It has no Cluster</span>;
  }
  return (
    <>
      {mixed && <Badge tone="warn">Mixed</Badge>}
      <ul className="lines">
        {clusters.map((cluster) => (
          <li key={cluster.name}>
            <ClusterName name={cluster.name} environment={name} />{" "}
            {cluster.promoted === undefined ? (
              <span className="none">nothing yet</span>
            ) : (
              <RevisionName digest={cluster.promoted} environment={name} />
            )}
          </li>
        ))}
      </ul>
    </>
  );
}

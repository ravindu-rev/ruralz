// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { usePages } from "../../app/pages";
import { given, useQuery } from "../../app/query";
import { liveEvery } from "../../app/resource";
import type { ScreenProps } from "../../app/screen";
import { ConditionsSummary } from "../../control/Conditions";
import { clustersOf, EnvironmentField } from "../../control/choose";
import { Led } from "../../control/Findings";
import { ClusterName, EnvironmentName, RevisionName } from "../../control/names";
import { toRollout } from "../../control/places";
import { nodesText } from "../../control/nodes";
import { standingOf } from "../../control/rollouts";
import { strategies } from "../../control/strategy";
import { StateBadge } from "../../ui/Badge";
import { Link } from "../../ui/Link";
import { MoreOf } from "../../ui/Loaded";
import { Page } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { ClusterPage } from "./ClusterPage";

const names = ["environment"] as const;

/** The Clusters, or one of them. */
export function Clusters({ rest }: ScreenProps) {
  const [name] = rest;
  return name === undefined ? <ClusterList /> : <ClusterPage key={name} name={name} />;
}

/** The Clusters that the user's roles cover, with what each runs. */
function ClusterList() {
  const {
    values: { environment },
    change,
  } = useQuery(names);
  const live = usePages("clusters.list", { query: given({ environment }) }, clustersOf, liveEvery);
  return (
    <Page title="Clusters">
      <div className="row" role="group" aria-label="Filter the Clusters">
        <EnvironmentField
          value={environment}
          onChange={(value) => {
            change({ environment: value });
          }}
          none="Any Environment"
          filters
        />
      </div>
      <Led what="the Clusters" live={live}>
        {({ items }) => (
          <>
            <Table
              caption="Clusters"
              rows={items}
              rowKey={({ name }) => name}
              empty={
                environment === ""
                  ? "No Cluster is defined, or your roles cover none."
                  : `Environment ${environment} has no Cluster that your roles cover.`
              }
              room={72}
              columns={[
                {
                  name: "Cluster",
                  names: true,
                  cell: (one) => <ClusterName name={one.name} environment={one.environment} />,
                },
                {
                  name: "Environment",
                  cell: (one) => <EnvironmentName name={one.environment} />,
                },
                {
                  name: "Completed last",
                  cell: ({ promoted, environment: recordedBy }) =>
                    promoted === undefined ? (
                      <span className="none">Nothing yet</span>
                    ) : (
                      <RevisionName digest={promoted} environment={recordedBy} />
                    ),
                },
                {
                  name: "Nodes",
                  cell: (cluster) => <span className="words">{nodesText(cluster)}</span>,
                },
                { name: "Strategy", cell: ({ strategy }) => strategies[strategy] },
                {
                  name: "Newest change",
                  cell: ({ conditions }) => <ConditionsSummary conditions={conditions} />,
                },
                {
                  name: "Rollout",
                  cell: ({ rollout }) =>
                    rollout === undefined ? (
                      <span className="none">None under way</span>
                    ) : (
                      <Link to={toRollout(rollout.id)}>
                        <StateBadge state={standingOf(rollout)} />
                      </Link>
                    ),
                },
              ]}
            />
            <MoreOf live={live} />
          </>
        )}
      </Led>
    </Page>
  );
}

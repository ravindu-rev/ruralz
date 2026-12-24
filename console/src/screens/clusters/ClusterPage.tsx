// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { ClusterDetail } from "../../api/schema.gen";
import { useRefusal } from "../../app/context";
import { usePages } from "../../app/pages";
import { liveEvery, useAPI } from "../../app/resource";
import { Conditions } from "../../control/Conditions";
import { Led } from "../../control/Findings";
import { EnvironmentName, RevisionName } from "../../control/names";
import { Revert, Targets } from "../../control/Revert";
import type { Target } from "../../control/targets";
import { toNodes, toRevocations } from "../../control/places";
import { nodesText } from "../../control/nodes";
import { RolloutsTable } from "../../control/RolloutsTable";
import { rolloutsOf } from "../../control/rollouts";
import { SourceName } from "../../control/source";
import { strategyFacts } from "../../control/strategy";
import { countText } from "../../ui/count";
import { Facts } from "../../ui/Facts";
import { Link } from "../../ui/Link";
import { Listed } from "../../ui/Loaded";
import { Page, Section } from "../../ui/Page";
import { Time } from "../../ui/Time";

/** One Cluster: how it receives Revisions, what its Nodes run, and what it may return to. */
export function ClusterPage({ name }: { name: string }) {
  const live = useAPI("clusters.get", { path: { name } }, liveEvery);
  // What the user chose stays what they saw, whatever is read meanwhile.
  const [chosen, setChosen] = useState<{ cluster: ClusterDetail; target: Target }>();
  return (
    <Page title={`Cluster ${name}`} up={{ to: "/clusters", text: "All Clusters" }}>
      <Led what="the Cluster" live={live}>
        {(cluster) => (
          <>
            <About cluster={cluster} />
            <Section title="Newest change">
              <Conditions conditions={cluster.conditions} />
            </Section>
            {cluster.rollout !== undefined && (
              <Section title="Rollout under way">
                <RolloutsTable
                  caption="The Rollout under way"
                  rollouts={[cluster.rollout]}
                  empty=""
                  single
                />
              </Section>
            )}
            <Section title="Revert">
              <p>
                A revert returns the Cluster to a Revision it completed before, by a Rollout of its
                own. While a Rollout is under way, roll that one back instead.
              </p>
              <Targets
                cluster={cluster}
                onChoose={(target) => {
                  setChosen({ cluster, target });
                }}
              />
            </Section>
          </>
        )}
      </Led>
      <History name={name} />
      {chosen !== undefined && (
        <Revert
          {...chosen}
          onClose={() => {
            setChosen(undefined);
          }}
        />
      )}
    </Page>
  );
}

function About({ cluster }: { cluster: ClusterDetail }) {
  const { name, environment, spec, source, at, strategy, running } = cluster;
  const { promoted, assigned, base } = cluster;
  const lists = useRefusal("revocations.list", { cluster: name, environment }) === undefined;
  const revision = (digest: string | undefined, none: string) =>
    digest === undefined ? (
      <span className="none">{none}</span>
    ) : (
      <RevisionName digest={digest} environment={environment} />
    );
  return (
    <Facts
      facts={[
        { name: "Environment", value: <EnvironmentName name={environment} /> },
        { name: "Region", value: spec.region },
        { name: "Completed last", value: revision(promoted, "Nothing yet") },
        { name: "Assigned", value: revision(assigned, "Nothing yet") },
        {
          name: "Nodes that wait keep",
          value: base !== undefined && base !== assigned && revision(base, ""),
        },
        {
          name: "Nodes",
          value: (
            <>
              {nodesText(cluster)} <Link to={toNodes({ cluster: name })}>List them</Link>
            </>
          ),
        },
        {
          name: "They run",
          value: running.length > 0 && (
            <ul className="lines">
              {running.map(({ digest = "", nodes }) => (
                <li key={digest}>
                  {revision(digest === "" ? undefined : digest, "No Revision")} on{" "}
                  {countText(nodes, "Node")}
                </li>
              ))}
            </ul>
          ),
        },
        {
          name: "Revoked credentials",
          value: lists && <Link to={toRevocations({ cluster: name })}>Revocation list</Link>,
        },
        ...strategyFacts(strategy, spec.rollout),
        { name: "Defined since", value: <Time value={at} /> },
        { name: "Defined by", value: <SourceName source={source} /> },
      ]}
    />
  );
}

/** The Cluster's Rollouts, which are its history. */
function History({ name }: { name: string }) {
  const live = usePages("rollouts.list", { query: { cluster: name } }, rolloutsOf, liveEvery);
  return (
    <Section title="History">
      <Listed what="the history" live={live} more="There are older Rollouts.">
        {(rollouts) => (
          <RolloutsTable
            caption={`Rollouts to ${name}, newest first`}
            rollouts={rollouts}
            empty="Nothing was rolled out to it yet."
            single
          />
        )}
      </Listed>
    </Section>
  );
}

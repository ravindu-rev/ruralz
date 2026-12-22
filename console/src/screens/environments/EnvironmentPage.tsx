// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { EnvironmentDetail } from "../../api/schema.gen";
import { liveEvery, useAPI } from "../../app/resource";
import { Conditions } from "../../control/Conditions";
import { ClusterName, RevisionName } from "../../control/names";
import { toEditor, toPromotions, toRevisions, toRollouts } from "../../control/places";
import { SourceName, sourceFacts } from "../../control/source";
import { Badge } from "../../ui/Badge";
import { Diagnostics } from "../../ui/Diagnostics";
import { Facts } from "../../ui/Facts";
import { Link } from "../../ui/Link";
import { Loaded } from "../../ui/Loaded";
import { Page, Section } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";
import { Before } from "./Chain";
import { PromotionsTable } from "./PromotionsTable";

/** One Environment: its definition, what its Clusters run, its promotions and its builds. */
export function EnvironmentPage({ name }: { name: string }) {
  const live = useAPI("environments.get", { path: { name } }, liveEvery);
  return (
    <Page
      title={`Environment ${name}`}
      up={{ to: "/environments/chain", text: "All Environments" }}
    >
      <Loaded what="the Environment" live={live}>
        {(environment) => (
          <>
            <Definition environment={environment} />
            <Newest environment={environment} />
            <Clusters environment={environment} />
            <Section title="Promotions">
              <PromotionsTable
                promotions={environment.promotions}
                empty="None is open. Each new Revision starts one."
              />
              <p>
                <Link to={toPromotions({ environment: name })}>All promotions of {name}</Link>
              </p>
            </Section>
            <Builds environment={environment} />
          </>
        )}
      </Loaded>
    </Page>
  );
}

function Definition({ environment }: { environment: EnvironmentDetail }) {
  const { name, spec, source, at } = environment;
  const variables = Object.entries(spec.variables ?? {});
  return (
    <>
      <Facts
        facts={[
          { name: "Takes changes from", value: <Before environment={environment} /> },
          {
            name: "Overlay",
            value: <code>overlays/{spec.overlay ?? name}</code>,
          },
          {
            name: "Variables",
            value: variables.length > 0 && (
              <ul className="lines">
                {variables.map(([key, value]) => (
                  <li key={key}>
                    <code>
                      {key}={value}
                    </code>
                  </li>
                ))}
              </ul>
            ),
          },
          { name: "Defined since", value: <Time value={at} /> },
          { name: "Defined by", value: <SourceName source={source} /> },
        ]}
      />
      <ul className="row links">
        <li>
          <Link to={toRevisions(name)}>Revisions</Link>
        </li>
        <li>
          <Link to={toRollouts({ environment: name })}>Rollouts</Link>
        </li>
        <li>
          <Link to={toEditor(name)}>Bundle editor</Link>
        </li>
      </ul>
    </>
  );
}

/** How far the newest change came, and what is wrong with it. */
function Newest({ environment: { name, builds, conditions } }: { environment: EnvironmentDetail }) {
  const [newest] = builds;
  const { diagnostics = [] } = newest ?? {};
  return (
    <Section title="Newest change">
      <Conditions conditions={conditions} />
      {newest === undefined ? (
        <p>No change of its Bundle was built yet.</p>
      ) : (
        <Facts
          facts={[
            {
              name: "Revision",
              value:
                newest.digest === undefined ? (
                  "None, as its build failed"
                ) : (
                  <RevisionName digest={newest.digest} environment={name} />
                ),
            },
            ...sourceFacts(newest.source),
          ]}
        />
      )}
      {diagnostics.length > 0 && <Diagnostics items={diagnostics} />}
    </Section>
  );
}

function Clusters({ environment }: { environment: EnvironmentDetail }) {
  const { name, clusters, mixed } = environment;
  return (
    <Section title="Clusters">
      {mixed && (
        <p className="notice warn">
          Its Clusters completed different Revisions. A promotion takes them one after another, in
          this order, and one that stopped leaves the rest behind until it is retried.
        </p>
      )}
      <Table
        caption={`Clusters of ${name}, in the order a promotion takes them`}
        rows={clusters}
        rowKey={(cluster) => cluster.name}
        empty="No Cluster names this Environment, so nothing delivers its Revisions."
        columns={[
          {
            name: "Cluster",
            names: true,
            cell: (cluster) => <ClusterName name={cluster.name} environment={name} />,
          },
          {
            name: "Completed last",
            cell: ({ promoted }) =>
              promoted === undefined ? (
                <span className="none">Nothing yet</span>
              ) : (
                <RevisionName digest={promoted} environment={name} />
              ),
          },
        ]}
      />
    </Section>
  );
}

function Builds({ environment: { name, builds } }: { environment: EnvironmentDetail }) {
  return (
    <Section title="Builds">
      <Table
        caption={`Builds of ${name}, newest first`}
        rows={builds}
        rowKey={({ id }) => id}
        empty="There is none yet."
        columns={[
          { name: "Time", cell: ({ at }) => <Time value={at} /> },
          { name: "Change", names: true, cell: ({ source }) => <SourceName source={source} /> },
          {
            name: "Result",
            cell: ({ digest, code, retry }) => {
              if (digest !== undefined) {
                return <RevisionName digest={digest} environment={name} />;
              }
              return (
                <>
                  <Badge tone="bad">Failed</Badge> {code !== undefined && <code>{code}</code>}
                  {retry === true && ", tried again"}
                </>
              );
            },
          },
          {
            name: "Schema levels",
            cell: ({ schemaLevels }) => (
              <ul className="lines">
                {Object.entries(schemaLevels).map(([version, level]) => (
                  <li key={version}>
                    <code>{version}</code> {level}
                  </li>
                ))}
              </ul>
            ),
          },
        ]}
      />
    </Section>
  );
}

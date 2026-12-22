// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Environment, Revision } from "../../api/schema.gen";
import { useAll } from "../../app/pages";
import { useQuery } from "../../app/query";
import { liveEvery, useAPI } from "../../app/resource";
import { EnvironmentField, RevisionField, environmentsOf } from "../../control/choose";
import { ClusterName, EnvironmentName, RevisionName } from "../../control/names";
import { resourcesOf } from "../../control/resource";
import { Signers } from "../../control/Signers";
import { SourceName } from "../../control/source";
import { Badge } from "../../ui/Badge";
import { Digest } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Json } from "../../ui/Json";
import { Loaded } from "../../ui/Loaded";
import { Page } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { artifactOf, currentOf, highRisk, imageOf, limitsText, specOf } from "./plugin";

/** The Plugins of a Revision, by default of the one that the Clusters of an Environment have. */
export function Plugins() {
  const { values, change } = useQuery(["environment", "digest"]);
  const live = useAll("environments.list", {}, environmentsOf, liveEvery);
  return (
    <Page title="Plugins">
      <Loaded what="the Environments" live={live}>
        {(environments) => {
          const name = values.environment;
          const environment =
            name === "" ? environments[0] : environments.find((one) => one.name === name);
          const digest =
            values.digest === "" && environment !== undefined
              ? currentOf(environment)
              : values.digest;
          return (
            <>
              <div className="row" role="group" aria-label="Choose a Revision">
                <EnvironmentField
                  value={environment?.name ?? name}
                  onChange={(chosen) => {
                    change({ environment: chosen, digest: "" });
                  }}
                />
                <RevisionField
                  environment={environment?.name ?? ""}
                  value={values.digest}
                  none="The promoted one"
                  onChange={(chosen) => {
                    change({ environment: environment?.name ?? "", digest: chosen });
                  }}
                />
              </div>
              {environment === undefined ? (
                name !== "" && (
                  <p className="empty">
                    There is no Environment {name}, or your roles do not cover it.
                  </p>
                )
              ) : digest === undefined || digest === "" ? (
                <p className="empty">{environment.name} has no Revision yet.</p>
              ) : (
                <Held key={digest} environment={environment} digest={digest} />
              )}
            </>
          );
        }}
      </Loaded>
    </Page>
  );
}

interface HeldProps {
  readonly environment: Environment;
  readonly digest: string;
}

/** The Plugins that a Revision holds, which never change once it is recorded. */
function Held({ environment, digest }: HeldProps) {
  const { name, clusters, mixed } = environment;
  const revision = useAPI("revisions.get", { path: { digest }, query: { environment: name } });
  const holders = clusters.filter(({ promoted }) => promoted === digest);
  return (
    <Loaded what="the Revision" live={revision}>
      {(data) => (
        <>
          <Facts
            facts={[
              { name: "Revision", value: <RevisionName digest={digest} environment={name} /> },
              { name: "Environment", value: <EnvironmentName name={name} /> },
              { name: "Source", value: <SourceName source={data.source} /> },
              {
                name: "Promoted to",
                value: (
                  <>
                    {holders.length === 0 ? (
                      <span className="none">No Cluster now</span>
                    ) : (
                      <ul className="lines">
                        {holders.map((cluster) => (
                          <li key={cluster.name}>
                            <ClusterName name={cluster.name} environment={name} />
                          </li>
                        ))}
                      </ul>
                    )}
                    {mixed && (
                      <p className="hint">The Clusters of {name} have different Revisions now.</p>
                    )}
                  </>
                ),
              },
            ]}
          />
          <PluginTable revision={data} />
        </>
      )}
    </Loaded>
  );
}

function PluginTable({ revision }: { revision: Revision }) {
  const { digest, environment } = revision;
  const live = useAll(
    "revisions.resources.list",
    { path: { digest }, query: { environment, kind: "Plugin" } },
    resourcesOf,
  );
  return (
    <Loaded what="the Plugins" live={live}>
      {(plugins) => (
        <Table
          caption="Plugins of the Revision"
          rows={plugins}
          rowKey={({ metadata }) => metadata.name}
          empty="The Revision holds no Plugin."
          room={86}
          columns={[
            { name: "Plugin", names: true, cell: ({ metadata }) => metadata.name },
            {
              name: "Artifact",
              cell: (plugin) => {
                const { name, tag, digest: content } = imageOf(specOf(plugin).image);
                return (
                  <>
                    <code className="wraps">{name}</code>
                    {tag !== undefined && <> {tag}</>}{" "}
                    <Digest value={content} what={`the digest of ${plugin.metadata.name}`} />
                  </>
                );
              },
            },
            { name: "ABI", cell: (plugin) => <code>{specOf(plugin).abi}</code> },
            {
              name: "Phases",
              cell: (plugin) => (
                <ul className="lines">
                  {specOf(plugin).phases.map((phase) => (
                    <li key={phase}>
                      <code>{phase}</code>
                    </li>
                  ))}
                </ul>
              ),
            },
            {
              name: "Capabilities",
              cell: (plugin) => <Capabilities granted={specOf(plugin).capabilities ?? []} />,
            },
            {
              name: "Limits",
              cell: (plugin) =>
                limitsText(specOf(plugin)) || <span className="none">Defaults</span>,
            },
            {
              name: "Signatures",
              cell: (plugin) => (
                <Signers revision={revision} artifact={artifactOf(imageOf(specOf(plugin).image))} />
              ),
            },
          ]}
          details={(plugin) => <Json value={plugin} />}
        />
      )}
    </Loaded>
  );
}

/** What a Plugin may do, everything else being denied. */
function Capabilities({ granted }: { granted: readonly string[] }) {
  return granted.length === 0 ? (
    <span className="none">None</span>
  ) : (
    <ul className="lines">
      {granted.map((capability) => (
        <li key={capability}>
          <code>{capability}</code>{" "}
          {highRisk.has(capability) && <Badge tone="warn">High risk</Badge>}
        </li>
      ))}
    </ul>
  );
}

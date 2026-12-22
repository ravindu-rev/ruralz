// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { Answer } from "../../api/client";
import { nodeStateValues, type Node, type NodeStatus } from "../../api/schema.gen";
import { useRefusal } from "../../app/context";
import { usePages } from "../../app/pages";
import { given, oneOf, useQuery } from "../../app/query";
import { liveEvery } from "../../app/resource";
import type { ScreenProps } from "../../app/screen";
import { ClusterField } from "../../control/choose";
import { Led } from "../../control/Findings";
import { ClusterName, NodeName, RevisionName } from "../../control/names";
import { memberStates, nodeStates, quarantineText, readinessText } from "../../control/nodes";
import { SchemaLevels } from "../../control/SchemaLevels";
import { Why } from "../../control/Why";
import { StateBadge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { SelectField } from "../../ui/Form";
import { MoreOf } from "../../ui/Loaded";
import { Page } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";
import { EnrollNode } from "./EnrollNode";
import { NodePage } from "./NodePage";

const names = ["cluster", "state"] as const;

/** The Nodes, or one of them. */
export function Nodes({ rest }: ScreenProps) {
  const [id] = rest;
  return id === undefined ? <NodeList /> : <NodePage key={id} id={id} />;
}

/** Takes the Nodes out of a page. */
function nodesOf(page: Answer<"nodes.list">): readonly Node[] {
  return page.nodes;
}

/** The enrolled Nodes of every Cluster that the user's roles cover, newest first. */
function NodeList() {
  const { values, change } = useQuery(names);
  const { cluster } = values;
  const state = oneOf(values.state, nodeStateValues);
  const [enrolling, setEnrolling] = useState(false);
  const refused = useRefusal("enrollment-tokens.create");
  const live = usePages("nodes.list", { query: given({ cluster, state }) }, nodesOf, liveEvery);
  return (
    <Page
      title="Nodes"
      actions={
        <Button
          refusal={refused}
          onClick={() => {
            setEnrolling(true);
          }}
        >
          Enroll a Node
        </Button>
      }
    >
      <div className="row" role="group" aria-label="Filter the Nodes">
        <ClusterField
          value={cluster}
          onChange={(value) => {
            change({ cluster: value });
          }}
          none="Any Cluster"
          filters
        />
        <SelectField
          name="state"
          label="State"
          value={state ?? ""}
          onChange={(value) => {
            change({ state: value });
          }}
          options={[
            { value: "", text: "Any state" },
            ...nodeStateValues.map((value) => ({ value, text: nodeStates[value].state.text })),
          ]}
        />
      </div>
      <Led what="the Nodes" live={live}>
        {({ items }) => (
          <>
            <Table
              caption="Nodes, newest first"
              rows={items}
              rowKey={({ nodeId }) => nodeId}
              empty={
                cluster === "" && state === undefined
                  ? "No Node is enrolled, or your roles cover none."
                  : "No Node matches."
              }
              room={78}
              columns={[
                {
                  name: "Node",
                  names: true,
                  cell: (node) => (
                    <NodeName
                      id={node.nodeId}
                      environment={node.environment}
                      cluster={node.cluster}
                    />
                  ),
                },
                {
                  name: "Cluster",
                  cell: (node) => (
                    <ClusterName name={node.cluster} environment={node.environment} />
                  ),
                },
                {
                  name: "State",
                  cell: ({ state: is, quarantine, status }) => (
                    <>
                      <StateBadge state={nodeStates[is].state} />
                      {is === "quarantined" && quarantine !== undefined && (
                        <p className="hint">
                          <Why reason={quarantineText(quarantine)} />
                        </p>
                      )}
                      {status?.nack !== undefined && (
                        <p>
                          <StateBadge state={memberStates.nack} /> <code>{status.nack.code}</code>
                        </p>
                      )}
                    </>
                  ),
                },
                {
                  name: "Runs",
                  cell: ({ status }) => status !== undefined && <Runs status={status} />,
                },
                {
                  name: "Version",
                  cell: ({ status }) =>
                    status !== undefined && (
                      <>
                        {status.binaryVersion === "" ? "Unknown" : status.binaryVersion}
                        <div className="hint">
                          <SchemaLevels levels={status.schemaLevels} />
                        </div>
                      </>
                    ),
                },
                {
                  name: "Readiness",
                  cell: ({ state: is, status }) =>
                    status === undefined
                      ? // A Node that cannot connect again reports nothing more.
                        is !== "revoked" &&
                        is !== "expired" && <span className="none">Not reported yet</span>
                      : readinessText(status),
                },
                {
                  name: "Last seen",
                  cell: ({ status }) => status !== undefined && <Time value={status.lastSeen} />,
                },
              ]}
            />
            <MoreOf live={live} text="There are Nodes that enrolled earlier." />
          </>
        )}
      </Led>
      {enrolling && (
        <EnrollNode
          cluster={cluster}
          onClose={() => {
            setEnrolling(false);
            live.settle();
          }}
        />
      )}
    </Page>
  );
}

/** The Revision that a Node runs, and the one it would start with where that is another. */
function Runs({ status: { activeDigest, lkgDigest } }: { status: NodeStatus }) {
  return (
    <>
      {activeDigest === undefined ? (
        <span className="none">No Revision</span>
      ) : (
        <RevisionName digest={activeDigest} />
      )}
      {lkgDigest !== undefined && lkgDigest !== activeDigest && (
        <p className="hint">
          Last-Known-Good <RevisionName digest={lkgDigest} />
        </p>
      )}
    </>
  );
}

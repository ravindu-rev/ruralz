// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState, type ReactNode } from "react";
import type { Answer } from "../../api/client";
import type { Drift } from "../../api/schema.gen";
import { useServices } from "../../app/context";
import { usePages } from "../../app/pages";
import { liveEvery } from "../../app/resource";
import { driftKinds, severities } from "../../control/drift";
import { Led } from "../../control/Findings";
import { useHoldRefusal } from "../../control/hold";
import {
  NodeButtons,
  NodeDecision,
  type ActedNode,
  type NodeAction,
} from "../../control/NodeActions";
import { ClusterName, EnvironmentName, NodeName, RevisionName } from "../../control/names";
import { toComparison } from "../../control/places";
import { Why } from "../../control/Why";
import { Badge, StateBadge } from "../../ui/Badge";
import { Digest } from "../../ui/Digest";
import { Link } from "../../ui/Link";
import { MoreOf } from "../../ui/Loaded";
import { Page } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";

/** Takes the Drift out of a page. */
function driftOf(page: Answer<"drift.list">): readonly Drift[] {
  return page.drift;
}

/** Every difference between what runs and what its sources say, the critical ones first. */
export function DriftList() {
  const live = usePages("drift.list", {}, driftOf, liveEvery);
  const { notices } = useServices();
  const held = useHoldRefusal() !== undefined;
  const [asked, setAsked] = useState<{ action: NodeAction; node: ActedNode }>();
  return (
    <Page title="Drift">
      {held && (
        <p className="notice warn">
          The restore hold is on, so Ruralz Control reports Drift and delivers nothing against it.
        </p>
      )}
      <Led what="the Drift" live={live}>
        {({ items }) => (
          <>
            <Table
              caption="Drift, critical first"
              rows={items}
              rowKey={keyOf}
              empty="Nothing differs from what its sources say."
              room={76}
              columns={[
                {
                  name: "What",
                  names: true,
                  cell: ({ kind, severity }) => (
                    <>
                      <StateBadge state={severities[severity]} /> {driftKinds[kind].name}
                    </>
                  ),
                },
                { name: "Where", cell: (drift) => <Where drift={drift} /> },
                { name: "Why", cell: (drift) => <Because drift={drift} /> },
                { name: "Revisions", cell: (drift) => <Digests drift={drift} /> },
                {
                  name: "Since",
                  cell: ({ since }) => since !== undefined && <Time value={since} />,
                },
              ]}
              actions={(drift) => {
                const node = nodeOf(drift);
                return (
                  node !== undefined && (
                    <NodeButtons
                      node={node}
                      onAsk={(action) => {
                        setAsked({ action, node });
                      }}
                    />
                  )
                );
              }}
            />
            <MoreOf live={live} />
          </>
        )}
      </Led>
      {asked !== undefined && (
        <NodeDecision
          {...asked}
          onDone={(text) => {
            notices.done(text);
            setAsked(undefined);
            live.settle();
          }}
          onClose={() => {
            setAsked(undefined);
          }}
        />
      )}
    </Page>
  );
}

/** Tells the entries apart, which have no ID. */
function keyOf({ kind, environment, cluster, nodeId, serverId, detail }: Drift): string {
  return JSON.stringify([kind, environment, cluster, nodeId, serverId, detail]);
}

/** Returns the Node that an entry is about, if it is about one. */
function nodeOf(drift: Drift): ActedNode | undefined {
  const { nodeId, cluster = "", environment = "", quarantined = false } = drift;
  return nodeId === undefined ? undefined : { nodeId, cluster, environment, quarantined };
}

/** The Node, Cluster, Environment or replica that an entry is about. */
function Where({ drift }: { drift: Drift }) {
  const { nodeId, cluster = "", environment = "", serverId } = drift;
  return (
    <>
      {nodeId !== undefined && (
        <Place kind="Node">
          <NodeName id={nodeId} environment={environment} cluster={cluster} />
        </Place>
      )}
      {cluster !== "" && (
        <Place kind="Cluster">
          <ClusterName name={cluster} environment={environment} />
        </Place>
      )}
      {cluster === "" && environment !== "" && (
        <Place kind="Environment">
          <EnvironmentName name={environment} />
        </Place>
      )}
      {serverId !== undefined && (
        <Place kind="Replica">
          <Link to="/settings/replicas">
            <code>{serverId}</code>
          </Link>
        </Place>
      )}
    </>
  );
}

/** What something is, in one piece however narrow its column is, and its name. */
function Place({ kind, children }: { kind: string; children: ReactNode }) {
  return (
    <p>
      <span className="whole">{kind}</span> {children}
    </p>
  );
}

/** What was found, whether the Node is held back for it, and what ends it. */
function Because({ drift: { kind, code, detail, quarantined } }: { drift: Drift }) {
  return (
    <>
      <p>
        <Why code={code} reason={detail} />{" "}
        {quarantined === true && <Badge tone="bad">Quarantined</Badge>}
      </p>
      <p className="hint">{driftKinds[kind].ends}</p>
    </>
  );
}

/** The digest that runs and the one that should. */
function Digests({ drift }: { drift: Drift }) {
  const { kind, digest, expected, environment } = drift;
  const { digests: [runs, wants] = ["Runs", "Expected"] } = driftKinds[kind];
  if (kind === "process-configuration") {
    return (
      <>
        {digest !== undefined && (
          <p>
            {runs} <Digest value={digest} what="the digest that the replica applies" />
          </p>
        )}
        {expected !== undefined && (
          <p>
            {wants} <Digest value={expected} what="the digest that the leader applies" />
          </p>
        )}
      </>
    );
  }
  const both = digest !== undefined && expected !== undefined && environment !== undefined;
  return (
    <>
      {digest !== undefined && (
        <p>
          {/* What a Node runs, its Environment may not hold. */}
          {runs}{" "}
          <RevisionName
            digest={digest}
            environment={kind === "git-divergence" ? environment : undefined}
          />
        </p>
      )}
      {expected !== undefined && (
        <p>
          {wants} <RevisionName digest={expected} environment={environment} />
        </p>
      )}
      {kind === "git-divergence" && both && (
        <p>
          <Link
            to={toComparison({
              from: expected,
              fromEnvironment: environment,
              to: digest,
              environment,
            })}
          >
            Compare them
          </Link>
        </p>
      )}
    </>
  );
}

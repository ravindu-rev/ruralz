// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { Node, NodeAssignment, NodeStatus } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { useRefusal, useServices } from "../../app/context";
import { liveEvery, useAPI } from "../../app/resource";
import { Led } from "../../control/Findings";
import {
  NodeButtons,
  NodeDecision,
  type ActedNode,
  type NodeAction,
} from "../../control/NodeActions";
import { ClusterName, EnvironmentName, RevisionName, RolloutName } from "../../control/names";
import { deliveries, nodeStates, quarantineText, readinessText } from "../../control/nodes";
import { SchemaLevels } from "../../control/SchemaLevels";
import { Why } from "../../control/Why";
import { Badge, StateBadge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { countText, numberText, shareText } from "../../ui/count";
import { Digest } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Page, Section } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";

/** One Node: who it is, what it runs and what it answered, and how it leaves for good. */
export function NodePage({ id }: { id: string }) {
  const live = useAPI("nodes.get", { path: { nodeId: id } }, liveEvery);
  const { notices } = useServices();
  const [asked, setAsked] = useState<{ action: NodeAction | "revoke"; node: Node }>();
  const node = live.data;
  const close = () => {
    setAsked(undefined);
  };
  const done = (text: string) => {
    notices.done(text);
    close();
    live.settle();
  };
  return (
    <Page
      title={`Node ${id}`}
      up={{ to: "/nodes", text: "All Nodes" }}
      actions={
        node !== undefined && (
          <Actions
            node={node}
            onAsk={(action) => {
              setAsked({ action, node });
            }}
          />
        )
      }
    >
      <Led what="the Node" live={live}>
        {(data) => (
          <>
            <About node={data} />
            {data.status === undefined ? (
              <p>It has not reported to the replica that leads now, so what it runs is unknown.</p>
            ) : (
              <Reported node={data} status={data.status} />
            )}
          </>
        )}
      </Led>
      {asked?.action === "revoke" && <Revoke node={asked.node} onDone={done} onClose={close} />}
      {asked !== undefined && asked.action !== "revoke" && (
        <NodeDecision
          action={asked.action}
          node={actedOn(asked.node)}
          onDone={done}
          onClose={close}
        />
      )}
    </Page>
  );
}

/** Returns what an operator's action on a Node needs to know of it. */
function actedOn({ nodeId, cluster, environment, quarantine }: Node): ActedNode {
  return { nodeId, cluster, environment, quarantined: quarantine !== undefined };
}

interface ActionsProps {
  readonly node: Node;
  readonly onAsk: (action: NodeAction | "revoke") => void;
}

/** What may be done to a Node. One whose certificate admits it no more receives nothing. */
function Actions({ node, onAsk }: ActionsProps) {
  const { cluster, environment, state } = node;
  const refused = useRefusal("nodes.revoke", { cluster, environment });
  if (state === "revoked") {
    return null;
  }
  return (
    <>
      {state !== "expired" && <NodeButtons node={actedOn(node)} look="plain" onAsk={onAsk} />}
      <Button
        look="danger"
        refusal={refused}
        onClick={() => {
          onAsk("revoke");
        }}
      >
        Revoke
      </Button>
    </>
  );
}

/** What admits a Node: the ID of an Enrollment token, a ULID, or a service account. */
const tokenID = /^[0-9A-HJKMNP-TV-Z]{26}$/;

/** What Ruralz Control recorded of a Node, whatever it reports. */
function About({ node }: { node: Node }) {
  const { cluster, environment, state, admission, enrolledAt, certificateNotAfter } = node;
  const { revokedAt, quarantine } = node;
  return (
    <Facts
      facts={[
        {
          name: "State",
          value: (
            <>
              <StateBadge state={nodeStates[state].state} />
              <p>{nodeStates[state].means}</p>
            </>
          ),
        },
        {
          name: "Quarantined",
          value: quarantine !== undefined && (
            <>
              <Why reason={quarantineText(quarantine)} />
              <p>
                <Time value={quarantine.at} />
              </p>
            </>
          ),
        },
        {
          name: "Cluster",
          value: (
            <>
              <ClusterName name={cluster} environment={environment} /> of Environment{" "}
              <EnvironmentName name={environment} />
            </>
          ),
        },
        { name: "Enrolled", value: <Time value={enrolledAt} /> },
        {
          name: "Admitted by",
          value: (
            <>
              {tokenID.test(admission) ? "Enrollment token" : "Kubernetes service account"}{" "}
              <code>{admission}</code>
            </>
          ),
        },
        { name: "Certificate expires", value: <Time value={certificateNotAfter} /> },
        { name: "Revoked", value: revokedAt !== undefined && <Time value={revokedAt} /> },
      ]}
    />
  );
}

/** What a Node reported last. */
function Reported({ node, status }: { node: Node; status: NodeStatus }) {
  const { environment } = node;
  const { counters = {} } = status;
  const counts = Object.entries(counters);
  return (
    <>
      <Section title="What it runs">
        <Facts
          facts={[
            { name: "Connection", value: <Connection status={status} /> },
            {
              name: "Runs",
              value: (
                <Signed
                  digest={status.activeDigest}
                  keyID={status.activeSigningKeyId}
                  none="No Revision"
                />
              ),
            },
            {
              name: "Last-Known-Good",
              value: (
                <Signed digest={status.lkgDigest} keyID={status.lkgSigningKeyId} none="None kept" />
              ),
            },
            {
              name: "Version",
              value:
                status.binaryVersion === "" ? (
                  <span className="none">It names none</span>
                ) : (
                  status.binaryVersion
                ),
            },
            { name: "Schema levels", value: <SchemaLevels levels={status.schemaLevels} /> },
          ]}
        />
      </Section>
      <Section title="What it is assigned">
        <Facts
          facts={[
            {
              name: "Assigned",
              value: <Assigned assignment={status.owed} environment={environment} />,
            },
            { name: "Delivery", value: <StateBadge state={deliveries[status.delivery]} /> },
            {
              name: "Acknowledged",
              value: <Assigned assignment={status.acked} environment={environment} />,
            },
            {
              name: "Refused",
              value: status.nack !== undefined && <Refused nack={status.nack} />,
            },
            {
              name: "Re-delivery ordered",
              value: status.redeliveredAt !== undefined && <Time value={status.redeliveredAt} />,
            },
            {
              name: "Failed re-hashes",
              value: (status.rehashFailures ?? 0) > 0 && (
                <>
                  {countText(status.rehashFailures ?? 0, "time")} since it connected
                  {status.rehashFailedAt !== undefined && (
                    <>
                      , last <Time value={status.rehashFailedAt} />
                    </>
                  )}
                </>
              ),
            },
          ]}
        />
      </Section>
      {counts.length > 0 && (
        <Section title="Requests since each activation">
          <Table
            caption="Requests that the Node served with each Rollout's Revision"
            rows={counts}
            rowKey={([rollout]) => rollout}
            empty=""
            columns={[
              {
                name: "Rollout",
                names: true,
                cell: ([rollout]) => (
                  <RolloutName id={rollout} environment={environment} cluster={node.cluster} />
                ),
              },
              {
                name: "Requests",
                numeric: true,
                cell: ([, { requests }]) => numberText(requests),
              },
              {
                name: "5xx",
                numeric: true,
                cell: ([, { serverErrors, requests }]) => shareText(serverErrors, requests),
              },
              {
                name: "Rejections",
                numeric: true,
                cell: ([, { rejections }]) => numberText(rejections),
              },
            ]}
          />
        </Section>
      )}
      <Section title="What it trusts">
        <Facts
          facts={[
            {
              name: "Anchor set",
              value:
                status.anchorSetVersion === undefined ? (
                  <span className="none">None accepted</span>
                ) : (
                  <>
                    Version <code>{status.anchorSetVersion}</code>
                  </>
                ),
            },
            {
              name: "Revocations",
              value: `Acknowledged up to sequence ${numberText(status.revocationSeq)}`,
            },
            {
              name: "Revoked keys still served",
              value: (status.revokedKeysServed ?? []).length > 0 && <Served status={status} />,
            },
          ]}
        />
      </Section>
    </>
  );
}

/** Whether a replica holds the Node's Control Stream, and since when. */
function Connection({ status }: { status: NodeStatus }) {
  const { replica, connected, connectedAt, lastSeen } = status;
  return (
    <>
      {readinessText(status)}
      <p>
        {connected ? (
          <>
            Through <code>{replica}</code> since <Time value={connectedAt} />
          </>
        ) : (
          <>
            Last seen by <code>{replica}</code> <Time value={lastSeen} />
          </>
        )}
      </p>
    </>
  );
}

interface SignedProps {
  readonly digest: string | undefined;
  readonly keyID: string | undefined;
  readonly none: string;
}

/** A Revision that a Node keeps, which its Environment may not hold, and the key that signed it. */
function Signed({ digest, keyID, none }: SignedProps) {
  if (digest === undefined) {
    return <span className="none">{none}</span>;
  }
  return (
    <>
      <RevisionName digest={digest} />
      {keyID !== undefined && (
        <p>
          Signed by key <Digest value={keyID} what="the signing key's ID" />
        </p>
      )}
    </>
  );
}

interface AssignedProps {
  readonly assignment: NodeAssignment | undefined;
  readonly environment: string;
}

/** The Revision of an assignment and where that stands in the Cluster's order. */
function Assigned({ assignment, environment }: AssignedProps) {
  if (assignment === undefined) {
    return <span className="none">Nothing</span>;
  }
  const { digest, assignmentSeq, storeEpoch } = assignment;
  return (
    <>
      <RevisionName digest={digest} environment={environment} />
      <p>
        Assignment {numberText(assignmentSeq)} of epoch <code>{storeEpoch}</code>
      </p>
    </>
  );
}

/** The last NACK of what a Node is assigned. */
function Refused({ nack }: { nack: NonNullable<NodeStatus["nack"]> }) {
  const { code, detail, deterministic, at, count } = nack;
  return (
    <>
      <Badge tone="bad">NACK</Badge> <Why code={code} reason={detail} />
      <p>
        {deterministic
          ? "It says that the Revision always fails so, and is sent it no more."
          : "It is sent the Revision again."}
      </p>
      <p>
        {countText(count, "time")}, last <Time value={at} />
      </p>
    </>
  );
}

/** The revoked signing keys of identity providers that a Node still finds in their key sets. */
function Served({ status: { revokedKeysServed = [], revokedKeysCut } }: { status: NodeStatus }) {
  return (
    <>
      <ul className="lines">
        {revokedKeysServed.map(({ issuer, kid }) => (
          <li key={JSON.stringify([issuer, kid])}>
            <code>{kid}</code> of <code>{issuer}</code>
          </li>
        ))}
      </ul>
      {revokedKeysCut === true && <p>And more, which it did not name.</p>}
    </>
  );
}

interface RevokeProps {
  readonly node: Node;
  readonly onDone: (text: string) => void;
  readonly onClose: () => void;
}

/** Asks before a Node is revoked, which nothing takes back. */
function Revoke({ node: { nodeId, cluster }, onDone, onClose }: RevokeProps) {
  const revoke = useAction("nodes.revoke", () => {
    onDone(`Revoked Node ${nodeId}.`);
  });
  return (
    <Confirm
      title={`Revoke Node ${nodeId}`}
      action="Revoke"
      phrase={nodeId}
      danger
      busy={revoke.busy}
      error={revoke.error}
      onConfirm={() => {
        revoke.run({ path: { nodeId } }, `Revoke Node ${nodeId}`);
      }}
      onClose={onClose}
    >
      <p>
        Its connection to Ruralz Control ends within a second, and its certificates are refused and
        never renewed. This cannot be undone: it joins Cluster {cluster} again only under a new ID,
        with a new enrollment token or an admitted service account.
      </p>
      <p>It keeps serving what it runs until you stop it.</p>
    </Confirm>
  );
}

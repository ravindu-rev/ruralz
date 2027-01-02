// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { Client } from "../../api/client";
import { limits, type JoinToken, type Replicas as ReplicaList } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { useRefusal, useServices } from "../../app/context";
import { liveEvery, useAPI, useAPIs } from "../../app/resource";
import { ClustersFor } from "../../control/choose";
import { Led } from "../../control/Findings";
import { isRelay } from "../../control/health";
import { Health } from "../../control/Replicas";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { Dialog } from "../../ui/Dialog";
import { Digest } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Failure } from "../../ui/Failure";
import { Choices, Form, SelectField } from "../../ui/Form";
import { listText } from "../../ui/list";
import { Secret } from "../../ui/Secret";
import { Time } from "../../ui/Time";

type Replica = ReplicaList["replicas"][number];

/** The replicas and relays: their health for a viewer, and all there is to operate them for an admin. */
export function Replicas() {
  return useRefusal("replicas.list") === undefined ? <OperatedReplicas /> : <ReplicaHealthOnly />;
}

function ReplicaHealthOnly() {
  return (
    <Led what="the replicas" live={useAPI("replicas.health", {}, liveEvery)}>
      {(health, stale) => <Health health={health} stale={stale} />}
    </Led>
  );
}

/** Reads the replicas' health, and by server ID what only an admin reads of each. */
async function readReplicas(client: Client, signal: AbortSignal) {
  const [health, { replicas }] = await Promise.all([
    client.call("replicas.health", {}, { signal }),
    client.call("replicas.list", {}, { signal }),
  ]);
  return { health, members: new Map(replicas.map((replica) => [replica.serverId, replica])) };
}

/** What a dialog of the screen acts on. */
type Asked = { readonly kind: "transfer" | "remove"; readonly replica: Replica } | undefined;

function OperatedReplicas() {
  const live = useAPIs(readReplicas, liveEvery);
  const { notices } = useServices();
  const [adding, setAdding] = useState(false);
  const [asked, setAsked] = useState<Asked>();
  const close = () => {
    setAsked(undefined);
  };
  const done = (text: string) => {
    notices.done(text);
    close();
    live.settle();
  };
  return (
    <>
      <div className="toolbar">
        <Button
          look="primary"
          onClick={() => {
            setAdding(true);
          }}
        >
          Add a replica or relay
        </Button>
      </div>
      <Led what="the replicas" live={live}>
        {({ health, members }, stale) => (
          <Health
            health={health}
            stale={stale}
            details={({ serverId }) => <Member replica={members.get(serverId)} />}
            actions={({ serverId }) => (
              <Actions
                replica={members.get(serverId)}
                spare={health.replicas.some((one) => !one.leader && one.membership === "voter")}
                onAsk={(kind, replica) => {
                  setAsked({ kind, replica });
                }}
              />
            )}
          />
        )}
      </Led>
      {asked?.kind === "transfer" && (
        <TransferLeadership
          replica={asked.replica}
          onDone={() => {
            done("Another replica leads now.");
          }}
          onClose={close}
        />
      )}
      {asked?.kind === "remove" && (
        <RemoveReplica
          replica={asked.replica}
          onDone={() => {
            done(`Removed ${nounOf(asked.replica)} ${asked.replica.serverId}.`);
          }}
          onClose={close}
        />
      )}
      {adding && (
        <Add
          onClose={() => {
            setAdding(false);
            live.settle();
          }}
        />
      )}
    </>
  );
}

/** Returns what the texts call a replica or a relay. */
function nounOf(replica: Replica): string {
  return isRelay(replica) ? "regional relay" : "replica";
}

/** What only an admin reads of a replica or a relay. */
function Member({ replica }: { replica: Replica | undefined }) {
  if (replica === undefined) {
    return <p>It has just joined or left.</p>;
  }
  const { address, appliedIndex, snapshotIndex, configDigest, lastReport } = replica;
  const relay = isRelay(replica);
  return (
    <Facts
      facts={[
        { name: relay ? "Address for its Nodes" : "Peer address", value: <code>{address}</code> },
        { name: "Applied index", value: appliedIndex ?? "Unknown" },
        ...(relay ? [] : [{ name: "Snapshot index", value: snapshotIndex ?? "None" }]),
        {
          name: "Process configuration",
          value: configDigest !== undefined && (
            <Digest value={configDigest} what="the configuration digest" />
          ),
        },
        { name: "Last report", value: lastReport !== undefined && <Time value={lastReport} /> },
      ]}
    />
  );
}

interface ActionsProps {
  readonly replica: Replica | undefined;
  /** Whether another voter can take over the lead. */
  readonly spare: boolean;
  readonly onAsk: (kind: "transfer" | "remove", replica: Replica) => void;
}

/** The buttons that act on a replica. */
function Actions({ replica, spare, onAsk }: ActionsProps) {
  if (replica === undefined) {
    return null;
  }
  const { serverId, leader } = replica;
  return (
    <>
      {leader && (
        <Button
          look="quiet"
          label={`Transfer leadership off ${serverId}`}
          refusal={spare ? undefined : "No other voter can take over."}
          onClick={() => {
            onAsk("transfer", replica);
          }}
        >
          Transfer leadership
        </Button>
      )}
      <Button
        look="quiet"
        label={`Remove ${serverId}`}
        refusal={leader ? "It leads: transfer leadership to another voter first." : undefined}
        onClick={() => {
          onAsk("remove", replica);
        }}
      >
        Remove
      </Button>
    </>
  );
}

interface AskProps {
  readonly replica: Replica;
  readonly onDone: () => void;
  readonly onClose: () => void;
}

function TransferLeadership({ replica: { serverId }, onDone, onClose }: AskProps) {
  const transfer = useAction("replicas.transfer", onDone);
  return (
    <Confirm
      title="Transfer leadership"
      action="Transfer leadership"
      busy={transfer.busy}
      error={transfer.error}
      onConfirm={() => {
        transfer.run({ path: { serverId } }, `Transfer leadership off ${serverId}`);
      }}
      onClose={onClose}
    >
      <p>
        The voter that has caught up furthest takes over from <code>{serverId}</code>, which keeps
        running and voting. Changes wait for up to 10 seconds meanwhile, and Nodes keep serving.
      </p>
    </Confirm>
  );
}

function RemoveReplica({ replica, onDone, onClose }: AskProps) {
  const { serverId, address, membership } = replica;
  const noun = nounOf(replica);
  const remove = useAction("replicas.delete", onDone);
  return (
    <Confirm
      title={`Remove a ${noun}`}
      action={`Remove ${noun}`}
      phrase={serverId}
      danger
      busy={remove.busy}
      error={remove.error}
      onConfirm={() => {
        remove.run({ path: { serverId } }, `Remove ${noun} ${serverId}`);
      }}
      onClose={onClose}
    >
      {isRelay(replica) ? (
        <p>
          The relay at <code>{address}</code> gets nothing more from this deployment, its peer
          certificates are revoked, and its Nodes move to their other address. Its volume can never
          join again. To replace it, add a relay with an empty volume afterwards.
        </p>
      ) : (
        <p>
          The {membership === "voter" ? "voter" : "replica"} at <code>{address}</code> leaves the
          Control Store and its peer certificates are revoked, so its volume can never join again.
          To replace it, add a replica with an empty volume afterwards.
        </p>
      )}
    </Confirm>
  );
}

/** What a join token makes of who redeems it. */
const roles: readonly { value: JoinToken["role"]; text: string }[] = [
  { value: "replica", text: "Replica: votes in the Control Store" },
  {
    value: "relay",
    text: "Regional relay, Planned (M4: Multi-region): serves Nodes of some Clusters, never votes",
  },
];

/** Admits one replica or relay: which one, then the token that does it, shown once. */
function Add({ onClose }: { onClose: () => void }) {
  const [token, setToken] = useState<JoinToken>();
  if (token !== undefined) {
    return <Joining token={token} onClose={onClose} />;
  }
  return (
    <Dialog title="Add a replica or relay" onClose={onClose}>
      <p>A join token admits one of them, once.</p>
      <Mint onMinted={setToken} onClose={onClose} />
    </Dialog>
  );
}

interface MintProps {
  readonly onMinted: (token: JoinToken) => void;
  readonly onClose: () => void;
}

function Mint({ onMinted, onClose }: MintProps) {
  const [role, setRole] = useState<JoinToken["role"]>("replica");
  const [clusters, setClusters] = useState<ReadonlySet<string>>(new Set());
  const mint = useAction("replicas.create", onMinted);
  const relay = role === "relay";
  return (
    <Form
      errors={{ clusters: relay ? clustersError(clusters.size) : undefined }}
      onSubmit={() => {
        mint.run(
          { body: relay ? { role, clusters: [...clusters] } : { role } },
          `Mint a join token for a ${relay ? "regional relay" : "replica"}`,
        );
      }}
    >
      <SelectField name="role" label="Role" value={role} onChange={setRole} options={roles} />
      {relay && (
        <ClustersFor name="replicas.create">
          {(names) => (
            <Choices
              name="clusters"
              label="Clusters that it serves"
              choices={names.map((name) => ({ value: name, text: name, refusal: undefined }))}
              empty="No Cluster is defined."
              chosen={clusters}
              onChange={setClusters}
            />
          )}
        </ClustersFor>
      )}
      {mint.error !== undefined && (
        <Failure error={mint.error} title="Minting a join token failed" />
      )}
      <div className="buttons">
        <Button onClick={onClose}>Cancel</Button>
        <Button type="submit" look="primary" busy={mint.busy}>
          Mint a token
        </Button>
      </div>
    </Form>
  );
}

/** Returns what is wrong with a number of Clusters for one relay. */
function clustersError(count: number): string | undefined {
  const { maxItems } = limits.JoinTokenRequest.clusters;
  if (count === 0) {
    return "Choose at least one Cluster.";
  }
  return count > maxItems ? `Choose at most ${maxItems} Clusters.` : undefined;
}

/** Shows a join token, once, with how the new replica or relay redeems it. */
function Joining({ token, onClose }: { token: JoinToken; onClose: () => void }) {
  const relay = token.role === "relay";
  return (
    <Dialog title={relay ? "Add a regional relay" : "Add a replica"} onClose={onClose} wide>
      <p>
        This join token admits one{" "}
        {relay ? `regional relay of ${listText(token.clusters ?? [])}` : "replica"}, until{" "}
        <Time value={token.expires} />. It is shown only now.
      </p>
      <Secret label="Join token" value={token.token} />
      {relay ? (
        <p>
          On the relay&apos;s host, with an empty data directory, store the token in a file and run
          these commands. <code>--advertise</code> is the address that the Nodes of its Region dial.
          Where the host does not reach <code>{token.peer}</code>, <code>--peer</code> is an address
          that leads to port 8092 of any replica, such as that of a load balancer.
        </p>
      ) : (
        <p>
          On the new replica&apos;s host, with an empty data directory, store the token in a file
          and run these commands. <code>--advertise</code> is the address the other replicas reach
          it at.
        </p>
      )}
      <Secret
        label="Join"
        value={`ruralz control join --peer ${token.peer} --advertise HOST:${relay ? 8091 : 8092} --join-token-file FILE`}
      />
      <Secret label="Serve" value="ruralz control serve" />
      <div className="buttons">
        <Button look="primary" onClick={onClose}>
          Done
        </Button>
      </div>
    </Dialog>
  );
}

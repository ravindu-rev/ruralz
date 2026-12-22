// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { Client } from "../../api/client";
import type { JoinToken, Replicas as ReplicaList } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { useRefusal, useServices } from "../../app/context";
import { liveEvery, useAPI, useAPIs } from "../../app/resource";
import { Led } from "../../control/Findings";
import { Health } from "../../control/Replicas";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { Dialog } from "../../ui/Dialog";
import { Digest } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Failure } from "../../ui/Failure";
import { Secret } from "../../ui/Secret";
import { Time } from "../../ui/Time";

type Replica = ReplicaList["replicas"][number];

/** The replicas: their health for a viewer, and all there is to operate them for an admin. */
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
  const [token, setToken] = useState<JoinToken>();
  const [asked, setAsked] = useState<Asked>();
  const mint = useAction("replicas.create", setToken);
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
          busy={mint.busy}
          onClick={() => {
            mint.run({}, "Mint a join token");
          }}
        >
          Add a replica
        </Button>
      </div>
      {mint.error !== undefined && (
        <Failure error={mint.error} title="Minting a join token failed" />
      )}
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
            done(`Removed replica ${asked.replica.serverId}.`);
          }}
          onClose={close}
        />
      )}
      {token !== undefined && (
        <Joining
          token={token}
          onClose={() => {
            setToken(undefined);
            live.settle();
          }}
        />
      )}
    </>
  );
}

/** What only an admin reads of a replica. */
function Member({ replica }: { replica: Replica | undefined }) {
  if (replica === undefined) {
    return <p>This replica has just joined or left.</p>;
  }
  const { address, appliedIndex, snapshotIndex, configDigest, lastReport } = replica;
  return (
    <Facts
      facts={[
        { name: "Peer address", value: <code>{address}</code> },
        { name: "Applied index", value: appliedIndex ?? "Unknown" },
        { name: "Snapshot index", value: snapshotIndex ?? "None" },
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
  const remove = useAction("replicas.delete", onDone);
  return (
    <Confirm
      title="Remove a replica"
      action="Remove replica"
      phrase={serverId}
      danger
      busy={remove.busy}
      error={remove.error}
      onConfirm={() => {
        remove.run({ path: { serverId } }, `Remove replica ${serverId}`);
      }}
      onClose={onClose}
    >
      <p>
        The {membership === "voter" ? "voter" : "replica"} at <code>{address}</code> leaves the
        Control Store and its peer certificates are revoked, so its volume can never join again. To
        replace it, add a replica with an empty volume afterwards.
      </p>
    </Confirm>
  );
}

/** Shows a join token, once, with how the new replica redeems it. */
function Joining({ token, onClose }: { token: JoinToken; onClose: () => void }) {
  return (
    <Dialog title="Add a replica" onClose={onClose} wide>
      <p>
        This join token admits one replica, until <Time value={token.expires} />. It is shown only
        now.
      </p>
      <Secret label="Join token" value={token.token} />
      <p>
        On the new replica&apos;s host, with an empty data directory, store the token in a file and
        run these commands. <code>--advertise</code> is the address the other replicas reach it at.
      </p>
      <Secret
        label="Join"
        value={`ruralz control join --peer ${token.peer} --advertise HOST:8092 --join-token-file FILE`}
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

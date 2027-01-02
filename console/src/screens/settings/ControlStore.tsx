// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import { sentence } from "../../api/errors";
import type { ControlStore as Store, RestoreHoldState } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { useRefusal, useServices } from "../../app/context";
import { liveEvery, useAPI } from "../../app/resource";
import { Led } from "../../control/Findings";
import { Badge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { Digest } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Section } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";
import { ConfirmHold, Hold, HoldNotice } from "./Hold";

/** The Control Store: its version for a viewer, and its upgrade and restores for an admin. */
export function ControlStore() {
  const refusal = useRefusal("control-store.get");
  return refusal === undefined ? <OperatedStore /> : <StoreOfHealth />;
}

/** What the replicas' health says of the Control Store. */
function StoreOfHealth() {
  return (
    <Led what="the Control Store" live={useAPI("replicas.health", {}, liveEvery)}>
      {({ version, hold }) => (
        <>
          {hold !== undefined && <HoldNotice hold={hold} />}
          <Facts facts={[{ name: "Control Store version", value: version }]} />
        </>
      )}
    </Led>
  );
}

function OperatedStore() {
  const live = useAPI("control-store.get", {}, liveEvery);
  const { notices } = useServices();
  const [finalizing, setFinalizing] = useState<string>();
  const [confirming, setConfirming] = useState<RestoreHoldState>();
  return (
    <>
      <Led what="the Control Store" live={live}>
        {(store) => (
          <>
            {store.hold !== undefined && (
              <Hold
                hold={store.hold}
                onConfirm={() => {
                  setConfirming(store.hold);
                }}
              />
            )}
            <Upgrade store={store} onFinalize={setFinalizing} />
            <Restores store={store} />
          </>
        )}
      </Led>
      {confirming !== undefined && (
        <ConfirmHold
          hold={live.data?.hold ?? confirming}
          onDone={(confirmed) => {
            notices.done(
              confirmed
                ? "The restore hold is confirmed, and deliveries resume."
                : "The restore hold was confirmed before.",
            );
            setConfirming(undefined);
            live.settle();
          }}
          onClose={() => {
            setConfirming(undefined);
          }}
        />
      )}
      {finalizing !== undefined && (
        <Finalize
          target={finalizing}
          onDone={(version) => {
            notices.done(`The Control Store is at version ${version}.`);
            setFinalizing(undefined);
            live.settle();
          }}
          onClose={() => {
            setFinalizing(undefined);
          }}
        />
      )}
    </>
  );
}

interface UpgradeProps {
  readonly store: Store;
  readonly onFinalize: (target: string) => void;
}

/** Shows the version that a replica or a relay reported last. */
function reportedVersion({
  reported,
  binaryVersion,
}: Pick<Store["replicas"][number], "reported" | "binaryVersion">) {
  return reported ? binaryVersion : <Badge tone="warn">Not reported</Badge>;
}

/** The version, whether the next one can be finalized, and what each replica and relay reported for it. */
function Upgrade({ store, onFinalize }: UpgradeProps) {
  const { version, target, lastAdvance, soakStart, soakEnds, heldSince, finalizesAt } = store;
  const { relays = [] } = store;
  const reason = target === undefined ? "No replica runs the next release." : "A condition fails.";
  return (
    <Section
      title="Version"
      actions={
        <Button
          refusal={store.ready ? undefined : reason}
          onClick={() => {
            if (target !== undefined) {
              onFinalize(target);
            }
          }}
        >
          Finalize the upgrade
        </Button>
      }
    >
      <Facts
        facts={[
          { name: "Control Store version", value: version },
          {
            name: "Next version",
            value:
              target === undefined ? undefined : (
                <>
                  {target}{" "}
                  {store.ready ? (
                    <Badge tone="ok">Ready to finalize</Badge>
                  ) : (
                    <Badge tone="info">Upgrade in progress</Badge>
                  )}
                </>
              ),
          },
          { name: "Soak started", value: soakStart && <Time value={soakStart} /> },
          { name: "Soak ends", value: soakEnds && <Time value={soakEnds} /> },
          { name: "Conditions hold since", value: heldSince && <Time value={heldSince} /> },
          { name: "Finalizes on its own", value: finalizesAt && <Time value={finalizesAt} /> },
          {
            name: "Last advance",
            value: lastAdvance && (
              <>
                {lastAdvance.from} to {lastAdvance.to} at index {lastAdvance.index},{" "}
                <Time value={lastAdvance.at} />
              </>
            ),
          },
        ]}
      />
      {target !== undefined && store.blockers.length > 0 && (
        <>
          <p>These conditions of a finalize fail:</p>
          <ul>
            {store.blockers.map((blocker) => (
              <li key={blocker}>{sentence(blocker)}</li>
            ))}
          </ul>
        </>
      )}
      <Table
        caption="Replica reports"
        rows={store.replicas}
        rowKey={({ serverId }) => serverId}
        empty="No replica is a member."
        columns={[
          { name: "Replica", names: true, cell: ({ serverId }) => <code>{serverId}</code> },
          { name: "Version", cell: reportedVersion },
          {
            name: "Snapshot index",
            numeric: true,
            cell: ({ snapshotIndex }) => snapshotIndex ?? "None",
          },
        ]}
      />
      {relays.length > 0 && (
        <Table
          caption="Regional relay reports"
          rows={relays}
          rowKey={({ serverId }) => serverId}
          empty=""
          columns={[
            { name: "Relay", names: true, cell: ({ serverId }) => <code>{serverId}</code> },
            { name: "Version", cell: reportedVersion },
          ]}
        />
      )}
    </Section>
  );
}

/** The restore this deployment came from and the deployments that it retires. */
function Restores({ store: { restore, retired = [] } }: { store: Store }) {
  if (restore === undefined && retired.length === 0) {
    return null;
  }
  return (
    <Section title="Restore">
      {restore !== undefined && (
        <Facts
          facts={[
            { name: "Restored", value: <Time value={restore.at} /> },
            { name: "Backup", value: <code>{restore.backup}</code> },
            { name: "Backup index", value: restore.backupIndex },
            { name: "Store epoch", value: <Time value={restore.storeEpoch} /> },
            { name: "Epoch before it", value: <Time value={restore.retiredStoreEpoch} /> },
            {
              name: "Node revocation list",
              value: restore.revocationList
                ? "Came with the restore"
                : "None, so Nodes enrolled before the restore enroll again",
            },
          ]}
        />
      )}
      {retired.length > 0 && (
        <Table
          caption="Retired deployments"
          rows={retired}
          rowKey={({ storeEpoch, serverCaFingerprint }) => `${storeEpoch} ${serverCaFingerprint}`}
          empty=""
          columns={[
            { name: "Store epoch", names: true, cell: (one) => <Time value={one.storeEpoch} /> },
            {
              name: "Server CA fingerprint",
              cell: ({ serverCaFingerprint }) => (
                <Digest value={serverCaFingerprint} what="the fingerprint of its server CA" />
              ),
            },
          ]}
        />
      )}
    </Section>
  );
}

interface FinalizeProps {
  readonly target: string;
  readonly onDone: (version: string) => void;
  readonly onClose: () => void;
}

function Finalize({ target, onDone, onClose }: FinalizeProps) {
  const finalize = useAction("control-store.finalize", ({ version }) => {
    onDone(version);
  });
  return (
    <Confirm
      title={`Finalize the upgrade to ${target}`}
      action="Finalize"
      phrase={target}
      danger
      busy={finalize.busy}
      error={finalize.error}
      onConfirm={() => {
        finalize.run({}, `Finalize the upgrade to ${target}`);
      }}
      onClose={onClose}
    >
      <p>
        The Control Store advances to version {target} and its data moves with it. It cannot be
        undone: going back to the release before takes a restore of a backup from before the
        upgrade, without what was written since.
      </p>
    </Confirm>
  );
}

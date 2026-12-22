// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import { sentence } from "../../api/errors";
import type { ControlStore as Store, ReplicaHealth, RestoreHold } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { useRefusal, useServices } from "../../app/context";
import { useAPI } from "../../app/resource";
import { Led } from "../../control/Findings";
import { healthEvery } from "../../control/health";
import { Badge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { Facts } from "../../ui/Facts";
import { Section } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";

/** The Control Store: its version for a viewer, and its upgrade and restores for an admin. */
export function ControlStore() {
  const refusal = useRefusal("control-store.get");
  return refusal === undefined ? <OperatedStore /> : <StoreOfHealth />;
}

/** What the replicas' health says of the Control Store. */
function StoreOfHealth() {
  return (
    <Led what="the Control Store" live={useAPI("replicas.health", {}, healthEvery)}>
      {({ version, hold }) => (
        <>
          <Hold hold={hold} />
          <Facts facts={[{ name: "Control Store version", value: version }]} />
        </>
      )}
    </Led>
  );
}

function OperatedStore() {
  const live = useAPI("control-store.get", {}, healthEvery);
  const { notices } = useServices();
  const [finalizing, setFinalizing] = useState<string>();
  return (
    <>
      <Led what="the Control Store" live={live}>
        {(store) => (
          <>
            <Hold hold={store.hold} />
            <Upgrade store={store} onFinalize={setFinalizing} />
            <Restores store={store} />
          </>
        )}
      </Led>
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

/** What started the restore hold. */
const holdReasons: Readonly<Record<RestoreHold["reason"], string>> = {
  restore: "this deployment was restored from a backup",
  rebuild: "this deployment started on an empty Control Store",
};

/** Tells the restore hold, while it is on. */
function Hold({ hold }: { hold: ReplicaHealth["hold"] }) {
  return (
    hold !== undefined && (
      <div className="notice warn">
        <span>
          The restore hold is on since <Time value={hold.since} />, as {holdReasons[hold.reason]}.
          Nothing new reaches a Node until an admin confirms it.
        </span>
      </div>
    )
  );
}

interface UpgradeProps {
  readonly store: Store;
  readonly onFinalize: (target: string) => void;
}

/** The version, whether the next one can be finalized, and what each replica reported for it. */
function Upgrade({ store, onFinalize }: UpgradeProps) {
  const { version, target, lastAdvance, soakStart, soakEnds, heldSince, finalizesAt } = store;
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
          {
            name: "Version",
            cell: ({ reported, binaryVersion }) =>
              reported ? binaryVersion : <Badge tone="warn">Not reported</Badge>,
          },
          {
            name: "Snapshot index",
            numeric: true,
            cell: ({ snapshotIndex }) => snapshotIndex ?? "None",
          },
        ]}
      />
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
              cell: ({ serverCaFingerprint }) => <code>{serverCaFingerprint}</code>,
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

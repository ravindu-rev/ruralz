// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Backup, BackupPage } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import type { BackupState } from "../../app/backup";
import { useServices } from "../../app/context";
import { usePages } from "../../app/pages";
import { liveEvery } from "../../app/resource";
import { useStore } from "../../app/store";
import { SignedFailure } from "../../control/SignedFailure";
import { Button } from "../../ui/Button";
import { countText, sizeText } from "../../ui/count";
import { Digest } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Identified } from "../../ui/Identified";
import { Listed } from "../../ui/Loaded";
import { save } from "../../ui/save";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";
import { jsonFile } from "./trust";

/** The name of the file with the Node revocation list. */
const revocationListFile = "ruralz-control.revoked";

function backupsOf({ backups }: BackupPage): readonly Backup[] {
  return backups;
}

/** The backups that were taken, with taking one and the list that a restore needs beside it. */
export function Backups() {
  const { backup } = useServices();
  const taking = useStore(backup);
  const live = usePages("backup.list", {}, backupsOf, liveEvery);
  const list = useAction("backup.revocation-list", (signed) => {
    save(jsonFile(signed), revocationListFile);
  });
  return (
    <>
      <div className="toolbar">
        <Button
          look="primary"
          busy={taking.received !== undefined}
          onClick={() => {
            backup.start(live.settle);
          }}
        >
          Back up now
        </Button>
        <Button
          busy={list.busy}
          onClick={() => {
            list.run({}, "Download the Node revocation list");
          }}
        >
          Download the Node revocation list
        </Button>
      </div>
      <Taking state={taking} />
      {list.error !== undefined && <SignedFailure error={list.error} />}
      <p>
        A backup holds the whole Control Store. Ruralz Control encrypts it to the public keys that
        its process configuration names in <code>backup.recipientFiles[]</code>, keeps no copy, and
        lists it here for as long as the audit log keeps its entries.
      </p>
      <Listed what="the backups" live={live} more="There are older backups.">
        {(backups) => <BackupTable backups={backups} />}
      </Listed>
    </>
  );
}

/** What becomes of the backup that this page takes. */
function Taking({ state: { received, saved, error } }: { state: BackupState }) {
  if (received !== undefined) {
    return (
      <div className="notice info">
        <span>
          <span role="status">
            The backup is under way. It goes on while you look at other screens, until you close
            this page.
          </span>{" "}
          {received > 0 && `${sizeText(received)} so far.`}
        </span>
      </div>
    );
  }
  if (saved !== undefined) {
    return (
      <div className="notice ok" role="status">
        <span>
          Your browser saved <code>{saved.name}</code>, {sizeText(saved.size)}. Now download the
          Node revocation list and keep it beside the backup: after a restore without that list
          every Node enrolls again.
        </span>
      </div>
    );
  }
  return error !== undefined && <SignedFailure error={error} />;
}

function BackupTable({ backups }: { backups: readonly Backup[] }) {
  return (
    <Table
      caption="Backups, newest first"
      rows={backups}
      rowKey={({ id }) => id}
      empty="No backup was taken that the audit log still tells of."
      room={64}
      columns={[
        { name: "Backup", names: true, cell: ({ id }) => <code>{id}</code> },
        { name: "Taken", cell: ({ at }) => <Time value={at} /> },
        { name: "By", cell: ({ by = "" }) => <Identified text={by} /> },
        { name: "Index", numeric: true, cell: ({ index }) => index },
        { name: "Size", numeric: true, cell: ({ size }) => sizeText(size) },
        {
          name: "Encrypted to",
          cell: ({ recipients }) => countText(recipients.length, "public key"),
        },
      ]}
      details={({ recipients, storeEpoch, digest }) => (
        <Facts
          facts={[
            {
              name: "Public keys",
              value: (
                <ul className="lines">
                  {recipients.map((id) => (
                    <li key={id}>
                      <Digest value={id} what="the ID of a public key" />
                    </li>
                  ))}
                </ul>
              ),
            },
            { name: "Store epoch", value: <Time value={storeEpoch} /> },
            { name: "Header digest", value: <Digest value={digest} what="the header digest" /> },
          ]}
        />
      )}
    />
  );
}

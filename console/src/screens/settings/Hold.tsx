// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { printable } from "../../api/path";
import type { RestoreHold, RestoreHoldState } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { ClusterName, RevisionName } from "../../control/names";
import { toNodes, toRevocations, toRollouts } from "../../control/places";
import { Badge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { countText } from "../../ui/count";
import { revisionText } from "../../ui/Digest";
import { Link } from "../../ui/Link";
import { Section } from "../../ui/Page";
import { Table, useMore } from "../../ui/Table";
import { Time } from "../../ui/Time";

/** What the connected Nodes of one Cluster run. */
type Adoption = RestoreHoldState["clusters"][number];

/** What started the restore hold. */
const holdReasons: Readonly<Record<RestoreHold["reason"], string>> = {
  restore: "this deployment was restored from a backup",
  rebuild: "this deployment started on an empty Control Store",
};

/** Which revocations the deployment lacks, by what started the hold. */
const lostRevocations: Readonly<Record<RestoreHold["reason"], string>> = {
  restore: "what was revoked since the backup",
  rebuild: "everything that was revoked before the rebuild",
};

/** Tells that the restore hold is on. */
export function HoldNotice({ hold: { since, reason } }: { hold: RestoreHold }) {
  return (
    <div className="notice warn">
      <span>
        The restore hold is on since <Time value={since} />, as {holdReasons[reason]}. Nothing new
        reaches a Node until an admin confirms it.
      </span>
    </div>
  );
}

/** Returns what an operator settles about a Cluster before the hold ends. */
export function troublesOf({ adopted, reported }: Adoption): readonly string[] {
  if (adopted === undefined) {
    return [
      "None of its connected Nodes runs a Revision, so it continues with the one it completed last, if any.",
    ];
  }
  const troubles: string[] = [];
  if (reported.length > 1) {
    troubles.push(
      `Its Nodes run ${countText(reported.length, "Revision")}, and those on another one receive ${revisionText(adopted)}.`,
    );
  }
  if (reported.some(({ digest, recorded }) => digest === adopted && !recorded)) {
    troubles.push(
      `Ruralz Control does not hold ${revisionText(adopted)}, so it can deliver it to no other Node.`,
    );
  }
  return troubles;
}

interface HoldProps {
  readonly hold: RestoreHoldState;
  readonly onConfirm: () => void;
}

/** The restore hold for an admin: what each Cluster continues with, and what to do before that. */
export function Hold({ hold, onConfirm }: HoldProps) {
  return (
    <Section
      title="Restore hold"
      actions={
        <Button look="primary" onClick={onConfirm}>
          Confirm the restore hold
        </Button>
      }
    >
      <HoldNotice hold={hold} />
      <Adoptions clusters={hold.clusters} />
      <p>Before you confirm it:</p>
      <ul>
        <li>
          Wait until the Nodes of every Cluster are back and report one Revision.{" "}
          <Link to={toNodes({})}>Nodes</Link>
        </li>
        <li>
          Pause each Rollout under way that is not to go on: it follows its plan again.{" "}
          <Link to={toRollouts({})}>Rollouts</Link>
        </li>
        <li>
          Add again {lostRevocations[hold.reason]}: a Node drops every entry that is not in this
          deployment&apos;s list. <Link to={toRevocations({})}>Revocations</Link>
        </li>
      </ul>
    </Section>
  );
}

function Adoptions({ clusters }: { clusters: readonly Adoption[] }) {
  const { shown, more } = useMore(clusters);
  return (
    <>
      <Table
        caption="What each Cluster continues with"
        rows={shown}
        rowKey={({ cluster }) => cluster}
        empty="No Cluster is defined, and no Node is connected."
        room={64}
        columns={[
          {
            name: "Cluster",
            names: true,
            cell: ({ cluster, environment }) =>
              environment === undefined ? (
                <>
                  {printable(cluster)} <Badge tone="warn">Not defined</Badge>
                </>
              ) : (
                <ClusterName name={cluster} environment={environment} />
              ),
          },
          { name: "Continues with", cell: (one) => <Adopted adoption={one} /> },
          {
            name: "Other Revisions its Nodes run",
            cell: ({ adopted, reported, environment }) => {
              const others = reported.filter(({ digest }) => digest !== adopted);
              return (
                others.length > 0 && (
                  <ul className="lines">
                    {others.map((one) => (
                      <li key={one.digest}>
                        <Reported reported={one} environment={environment} />
                      </li>
                    ))}
                  </ul>
                )
              );
            },
          },
          { name: "Nodes without a Revision", numeric: true, cell: ({ idle }) => idle },
        ]}
      />
      {more}
    </>
  );
}

function Adopted({ adoption }: { adoption: Adoption }) {
  const { adopted, reported, environment } = adoption;
  const run = reported.find(({ digest }) => digest === adopted);
  return (
    <>
      {run !== undefined && <Reported reported={run} environment={environment} />}
      {troublesOf(adoption).map((trouble) => (
        <p key={trouble}>
          <Badge tone="warn">Look first</Badge> {trouble}
        </p>
      ))}
    </>
  );
}

interface ReportedProps {
  readonly reported: Adoption["reported"][number];
  readonly environment: string | undefined;
}

/** A Revision that Nodes run; one that Ruralz Control does not hold has no page to go to. */
function Reported({ reported: { digest, nodes, recorded }, environment }: ReportedProps) {
  return (
    <>
      <RevisionName digest={digest} environment={recorded ? environment : undefined} />{" "}
      <span className="whole">on {countText(nodes, "Node")}</span>
    </>
  );
}

interface ConfirmHoldProps {
  readonly hold: RestoreHoldState;
  /** Called with whether this confirmation ended the hold, false when another one had. */
  readonly onDone: (confirmed: boolean) => void;
  readonly onClose: () => void;
}

/** Asks before the restore hold ends, with the Clusters that need a look first. */
export function ConfirmHold({ hold: { clusters }, onDone, onClose }: ConfirmHoldProps) {
  const confirm = useAction("control-store.confirm", ({ confirmed }) => {
    onDone(confirmed);
  });
  const open = clusters.flatMap(({ cluster, ...one }) => {
    const troubles = troublesOf({ cluster, ...one });
    return troubles.length === 0 ? [] : [{ cluster, troubles }];
  });
  const { shown, more } = useMore(open);
  return (
    <Confirm
      title="Confirm the restore hold"
      action="Confirm the hold"
      danger
      busy={confirm.busy}
      error={confirm.error}
      onConfirm={() => {
        confirm.run({}, "Confirm the restore hold");
      }}
      onClose={onClose}
    >
      <p>
        Deliveries resume. Each Cluster continues with the Revision that most of its connected Nodes
        run, Rollouts under way follow their plan, and Nodes take this deployment&apos;s revocation
        list in place of theirs. The hold cannot be put back.
      </p>
      {open.length === 0 ? (
        clusters.length > 0 && (
          <p>The connected Nodes of each Cluster run one Revision, which Ruralz Control holds.</p>
        )
      ) : (
        <>
          <p>{countText(open.length, "Cluster")} to look at first:</p>
          <ul>
            {shown.map(({ cluster, troubles }) => (
              <li key={cluster}>
                <strong>{printable(cluster)}</strong>: {troubles.join(" ")}
              </li>
            ))}
          </ul>
          {more}
        </>
      )}
    </Confirm>
  );
}

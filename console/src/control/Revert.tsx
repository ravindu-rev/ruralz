// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { ProblemError } from "../api/errors";
import type { ClusterDetail } from "../api/schema.gen";
import { useAction } from "../app/action";
import { usePrincipal, useServices } from "../app/context";
import { Badge } from "../ui/Badge";
import { Button } from "../ui/Button";
import { Confirm } from "../ui/Confirm";
import { revisionText } from "../ui/Digest";
import { Facts } from "../ui/Facts";
import { Link } from "../ui/Link";
import { Table } from "../ui/Table";
import { Time } from "../ui/Time";
import { useHoldRefusal } from "./hold";
import { RevisionName, RolloutName } from "./names";
import { toComparison, toRollout } from "./places";
import { isOlder, revertRefusal, type Target } from "./targets";
import { SourceName } from "./source";

interface TargetsProps {
  readonly cluster: ClusterDetail;
  /** Called with the Revision that the user wants the Cluster to return to. */
  readonly onChoose: (target: Target) => void;
}

/** The Revisions that a Cluster may return to, newest first, the one it serves among them. */
export function Targets({ cluster, onChoose }: TargetsProps) {
  const principal = usePrincipal();
  const hold = useHoldRefusal();
  const { name, environment, targets, promoted } = cluster;
  return (
    <Table
      caption={`Revisions that Cluster ${name} completed, newest first`}
      rows={targets}
      rowKey={({ digest }) => digest}
      empty="No Rollout is complete in this Cluster yet, so there is nothing to return to."
      room={70}
      columns={[
        {
          name: "Revision",
          names: true,
          cell: ({ digest, tombstoned }) => (
            <>
              <RevisionName digest={digest} environment={environment} />{" "}
              {digest === promoted && <Badge tone="info">Served</Badge>}{" "}
              {tombstoned && <Badge tone="bad">Tombstoned</Badge>}
            </>
          ),
        },
        { name: "Source", cell: ({ source }) => <SourceName source={source} /> },
        { name: "Completed", cell: ({ at }) => <Time value={at} /> },
        {
          name: "Rollout",
          cell: ({ rollout }) => (
            <RolloutName id={rollout} environment={environment} cluster={name} />
          ),
        },
      ]}
      actions={(target) => (
        <Button
          look="quiet"
          label={`Revert to ${revisionText(target.digest)}`}
          refusal={revertRefusal(cluster, target, principal, hold)}
          onClick={() => {
            onChoose(target);
          }}
        >
          Revert
        </Button>
      )}
    />
  );
}

interface RevertProps {
  readonly cluster: ClusterDetail;
  readonly target: Target;
  readonly onClose: () => void;
}

/** Asks before a Cluster returns to a Revision, and shows the Rollout that takes it there. */
export function Revert({ cluster, target, onClose }: RevertProps) {
  const { router, notices } = useServices();
  const { name, environment, promoted } = cluster;
  const revision = revisionText(target.digest);
  const show = (id: string, text: string) => {
    onClose();
    notices.done(text);
    router.navigate(toRollout(id));
  };
  const start = useAction(
    "rollouts.start",
    ({ id }) => {
      show(id, `Cluster ${name} returns to ${revision}.`);
    },
    {
      takes: (error) => {
        if (!(error instanceof ProblemError) || error.rollout === undefined) {
          return false;
        }
        show(
          error.rollout,
          `The return of Cluster ${name} to ${revision} waits for another approver.`,
        );
        return true;
      },
    },
  );
  return (
    <Confirm
      title={`Revert Cluster ${name} to ${revision}`}
      action="Start the Rollout"
      busy={start.busy}
      error={start.error}
      onConfirm={() => {
        start.run(
          { body: { cluster: name, digest: target.digest } },
          `Revert Cluster ${name} to ${revision}`,
        );
      }}
      onClose={onClose}
    >
      <Facts
        facts={[
          { name: "Revision", value: <code>{target.digest}</code> },
          { name: "Source", value: <SourceName source={target.source} /> },
          { name: "Completed", value: <Time value={target.at} /> },
          {
            name: "What changes",
            value: promoted !== undefined && promoted !== target.digest && (
              <Link
                to={toComparison({
                  from: promoted,
                  fromEnvironment: environment,
                  to: target.digest,
                  environment,
                })}
              >
                Compare it with {revisionText(promoted)}
              </Link>
            ),
          },
        ]}
      />
      <p>
        A Rollout delivers the Revision to the Nodes of the Cluster by its Rollout strategy, without
        the approvals and the Environment before that a promotion waits for.
      </p>
      <p>
        {isOlder(cluster, target)
          ? "It waits for another approver, as the Revision is older than the one replaced last."
          : "It waits for another approver when the change has security impact, grants a Capability or cannot be told."}
      </p>
    </Confirm>
  );
}

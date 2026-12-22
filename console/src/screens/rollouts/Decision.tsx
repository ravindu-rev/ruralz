// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { RolloutDetail } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { approvalsText } from "../../control/approval";
import { Impact } from "../../control/Impact";
import { Reject } from "../../control/Reasoned";
import { isHeld, reasonOf, rolloutStates, type RolloutAction } from "../../control/rollouts";
import { SourceName } from "../../control/source";
import { Why } from "../../control/Why";
import { Confirm } from "../../ui/Confirm";
import { countText } from "../../ui/count";
import { revisionText } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { CompareLink } from "./Approval";

interface DecisionProps {
  readonly action: RolloutAction;
  /** The Rollout as the user saw it when they asked for the action. */
  readonly rollout: RolloutDetail;
  readonly onDone: (text: string) => void;
  readonly onRejected: (text: string) => void;
  readonly onClose: () => void;
}

/** Asks before an action on a Rollout; pausing one takes no question. */
export function Decision({ action, rollout, onDone, onRejected, onClose }: DecisionProps) {
  switch (action) {
    case "approve":
      return <Approve rollout={rollout} onDone={onDone} onClose={onClose} />;
    case "reject":
      return <Discard rollout={rollout} onDone={onRejected} onClose={onClose} />;
    case "resume":
      return <Resume rollout={rollout} onDone={onDone} onClose={onClose} />;
    case "rollback":
      return <RollBack rollout={rollout} onDone={onDone} onClose={onClose} />;
    case "pause":
      return null;
  }
}

type DecideProps = Omit<DecisionProps, "action" | "onRejected">;

/** Returns what a revert does, in a few words. */
function revertText({ cluster, digest }: RolloutDetail): string {
  return `the revert of Cluster ${cluster} to ${revisionText(digest)}`;
}

function Approve({ rollout, onDone, onClose }: DecideProps) {
  const { id, digest, source, held, impact, startedBy } = rollout;
  const what = revertText(rollout);
  const { needs = 1, approvals = [] } = held ?? {};
  const left = needs - approvals.length - 1;
  const approve = useAction("rollouts.approve", (answer) => {
    onDone(
      isHeld(answer) && answer.held !== undefined
        ? `Approved ${what}: ${approvalsText(answer.held.approvals ?? [], answer.held.needs)}.`
        : `Approved ${what}.`,
    );
  });
  return (
    <Confirm
      title={`Approve ${what}`}
      action="Approve"
      busy={approve.busy}
      error={approve.error}
      onConfirm={() => {
        approve.run({ path: { id }, body: { digest } }, `Approve ${what}`);
      }}
      onClose={onClose}
    >
      <Facts
        facts={[
          { name: "Revision", value: <code>{digest}</code> },
          { name: "Source", value: <SourceName source={source} /> },
          { name: "Started by", value: startedBy },
          { name: "Impact", value: impact !== undefined && <Impact impact={impact} /> },
          { name: "What changes", value: <CompareLink rollout={rollout} /> },
        ]}
      />
      <p>
        The Rollout delivers the Revision to the Nodes of the Cluster
        {left > 0 ? `, once ${countText(left, "more approver")} approved it.` : "."}
      </p>
    </Confirm>
  );
}

function Discard({ rollout, onDone, onClose }: DecideProps) {
  const { id, digest } = rollout;
  const what = revertText(rollout);
  const reject = useAction("rollouts.reject", () => {
    onDone(`Rejected ${what}.`);
  });
  return (
    <Reject
      title={`Reject ${what}`}
      busy={reject.busy}
      error={reject.error}
      onConfirm={(reason) => {
        reject.run(
          { path: { id }, body: { digest, ...(reason !== undefined && { reason }) } },
          `Reject ${what}`,
        );
      }}
      onClose={onClose}
    >
      <p>The Cluster keeps what it runs, and the Rollout is discarded.</p>
    </Reject>
  );
}

function Resume({ rollout, onDone, onClose }: DecideProps) {
  const { id, cluster, code, pausedBy } = rollout;
  const reason = reasonOf(rollout);
  const resume = useAction("rollouts.resume", () => {
    onDone(`Resumed the Rollout to Cluster ${cluster}.`);
  });
  return (
    <Confirm
      title={`Resume the Rollout to Cluster ${cluster}`}
      action="Resume"
      busy={resume.busy}
      error={resume.error}
      onConfirm={() => {
        resume.run({ path: { id } }, `Resume the Rollout to Cluster ${cluster}`);
      }}
      onClose={onClose}
    >
      <Facts
        facts={[
          { name: "Paused by", value: pausedBy },
          {
            name: "Paused for",
            value: (code ?? reason) !== undefined && <Why code={code} reason={reason} />,
          },
        ]}
      />
      <p>{resumeText(rollout)}</p>
    </Confirm>
  );
}

/** What an operator's pause leaves undecided, where a Node refused the Revision. */
const undecided =
  " A Node refused the Revision: if Ruralz Control reproduces that, the Rollout fails as soon as it goes on.";

/** Returns what comes of resuming a Rollout, which depends on why it does not go on. */
function resumeText({ state, short, pausedBy, pausedFrom, outstanding }: RolloutDetail): string {
  if (state === "pending" || short === true) {
    return "It goes on with the Nodes that are connected now, without those that it still waits for. A Node that returns later receives the Revision with the last batch.";
  }
  const from =
    pausedFrom === undefined ? "" : ` in ${rolloutStates[pausedFrom].text.toLowerCase()}`;
  if (pausedBy === undefined) {
    return `You decide in place of the gates: it goes on${from} as if the batches sent so far had passed, their lagging Nodes left behind. The gates of the other batches still count.`;
  }
  const refused = outstanding.some((member) => member.state === "nack");
  return `It goes on${from} where it was paused. A gate window that is open keeps its times.${refused ? undecided : ""}`;
}

function RollBack({ rollout, onDone, onClose }: DecideProps) {
  const { id, cluster, digest, previous, promotion } = rollout;
  const title =
    previous === undefined
      ? `Roll back the first Rollout to Cluster ${cluster}`
      : `Roll back Cluster ${cluster} to ${revisionText(previous)}`;
  const rollback = useAction("rollouts.rollback", () => {
    onDone(`Rolling back Cluster ${cluster}.`);
  });
  return (
    <Confirm
      title={title}
      action="Roll back"
      phrase={cluster}
      danger
      busy={rollback.busy}
      error={rollback.error}
      onConfirm={() => {
        rollback.run({ path: { id } }, title);
      }}
      onClose={onClose}
    >
      <Facts
        facts={[
          { name: "Leaves", value: <code>{digest}</code> },
          { name: "Returns to", value: previous !== undefined && <code>{previous}</code> },
        ]}
      />
      <p>
        {previous === undefined
          ? "The Cluster ran no Revision before, so there is none to return to: the Rollout ends as rolled back only if no Node activated its Revision, and as failed otherwise."
          : "Every Node of the Cluster receives the Revision before again, all at once, and the Rollout ends."}
        {promotion !== undefined &&
          " The promotion that it belongs to stops, so the Clusters after this one keep what they run."}
      </p>
    </Confirm>
  );
}

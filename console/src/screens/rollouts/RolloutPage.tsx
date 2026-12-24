// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { RolloutDetail } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { usePrincipal, useServices } from "../../app/context";
import { liveEvery, useAPI } from "../../app/resource";
import { Led } from "../../control/Findings";
import { useHoldRefusal } from "../../control/hold";
import { ClusterName, EnvironmentName, PromotionName, RevisionName } from "../../control/names";
import { toRollouts } from "../../control/places";
import { Progress } from "../../control/RolloutsTable";
import { actionsOf, isHeld, rolloutRefusal, type RolloutAction } from "../../control/rollouts";
import { RolloutStanding } from "../../control/Standing";
import { sourceFacts } from "../../control/source";
import { strategyFacts } from "../../control/strategy";
import { Why } from "../../control/Why";
import { Button, type Look } from "../../ui/Button";
import { shareText } from "../../ui/count";
import { Facts } from "../../ui/Facts";
import { Failure } from "../../ui/Failure";
import { Page } from "../../ui/Page";
import { Time } from "../../ui/Time";
import { Approval } from "./Approval";
import { Batches } from "./Batches";
import { Decision } from "./Decision";
import { Outstanding } from "./Outstanding";

/** What the button of each action says, and how it looks. */
const buttons: Readonly<Record<RolloutAction, readonly [text: string, look: Look]>> = {
  approve: ["Approve", "primary"],
  reject: ["Reject", "danger"],
  pause: ["Pause", "plain"],
  resume: ["Resume", "primary"],
  rollback: ["Roll back", "danger"],
};

/** One Rollout: what it delivers, how far it came, what keeps it there and what to do about it. */
export function RolloutPage({ id }: { id: string }) {
  const live = useAPI("rollouts.get", { path: { id } }, liveEvery);
  const { notices, router } = useServices();
  const [asked, setAsked] = useState<{ action: RolloutAction; rollout: RolloutDetail }>();
  const rollout = live.data;
  const done = (text: string) => {
    notices.done(text);
    setAsked(undefined);
    live.settle();
  };
  const pause = useAction("rollouts.pause", ({ cluster }) => {
    done(`Paused the Rollout to Cluster ${cluster}.`);
  });
  return (
    <Page
      title={`Rollout ${id}`}
      up={{ to: "/rollouts", text: "All Rollouts" }}
      actions={
        rollout !== undefined && (
          <Actions
            rollout={rollout}
            busy={pause.busy}
            onAsk={(action) => {
              if (action === "pause") {
                pause.run({ path: { id } }, "Pause the Rollout");
              } else {
                setAsked({ action, rollout });
              }
            }}
          />
        )
      }
    >
      {pause.error !== undefined && <Failure error={pause.error} title="Pausing failed" />}
      <Led what="the Rollout" live={live}>
        {(data) => (
          <>
            <About rollout={data} />
            {data.held !== undefined && <Approval rollout={data} />}
            {data.plan.length > 0 && <Batches rollout={data} />}
            <Outstanding rollout={data} />
          </>
        )}
      </Led>
      {asked !== undefined && (
        <Decision
          {...asked}
          onDone={done}
          onRejected={(text) => {
            // Ruralz Control forgets a revert that is turned down.
            notices.done(text);
            router.navigate(toRollouts({ cluster: asked.rollout.cluster }));
          }}
          onClose={() => {
            setAsked(undefined);
          }}
        />
      )}
    </Page>
  );
}

interface ActionsProps {
  readonly rollout: RolloutDetail;
  /** Whether an action without a dialog runs. */
  readonly busy: boolean;
  readonly onAsk: (action: RolloutAction) => void;
}

/** What the Rollout takes as it stands. Nothing that delivers a Revision does in a restore hold. */
function Actions({ rollout, busy, onAsk }: ActionsProps) {
  const principal = usePrincipal();
  const hold = useHoldRefusal();
  return actionsOf(rollout).map((action) => {
    const [text, look] = buttons[action];
    const held = action === "resume" || action === "rollback" ? hold : undefined;
    return (
      <Button
        key={action}
        look={look}
        refusal={rolloutRefusal(rollout, action, principal) ?? held}
        busy={action === "pause" && busy}
        onClick={() => {
          onAsk(action);
        }}
      >
        {text}
      </Button>
    );
  });
}

function About({ rollout }: { rollout: RolloutDetail }) {
  const { cluster, environment, digest, previous, promotion, startedBy, source } = rollout;
  const { strategy, spec, baseline, at, startedAt, updatedAt, waitsFor, reason } = rollout;
  // What holds a Rollout that is held or paused stands beside its state already.
  const waits = !isHeld(rollout) && waitsFor?.reason !== reason ? waitsFor : undefined;
  return (
    <Facts
      facts={[
        { name: "State", value: <RolloutStanding rollout={rollout} /> },
        {
          name: "Waits for",
          value: waits !== undefined && <Why code={waits.code} reason={waits.reason} />,
        },
        { name: "Progress", value: <Progress rollout={rollout} /> },
        {
          name: "Cluster",
          value: (
            <>
              <ClusterName name={cluster} environment={environment} /> of Environment{" "}
              <EnvironmentName name={environment} />
            </>
          ),
        },
        { name: "Delivers", value: <RevisionName digest={digest} environment={environment} /> },
        {
          name: "Replaces",
          value:
            previous === undefined ? (
              <span className="none">Nothing, it is the Cluster's first</span>
            ) : (
              <RevisionName digest={previous} environment={environment} />
            ),
        },
        ...sourceFacts(source),
        {
          name: "Started by",
          value:
            promotion === undefined ? (
              startedBy !== undefined && `${startedBy}, as a revert`
            ) : (
              <>
                promotion <PromotionName id={promotion} environment={environment} />
              </>
            ),
        },
        ...strategyFacts(strategy, spec),
        {
          name: "5xx before it",
          value: baseline.requests > 0 && <Before baseline={baseline} />,
        },
        { name: "Recorded", value: <Time value={at} /> },
        {
          name: "First batch sent",
          value: startedAt !== undefined && <Time value={startedAt} />,
        },
        { name: "Updated", value: <Time value={updatedAt} /> },
      ]}
    />
  );
}

/** What the gates compare the batches with. */
function Before({ baseline: { requests, serverErrors, from } }: Pick<RolloutDetail, "baseline">) {
  return (
    <>
      {shareText(serverErrors, requests)} of {requests.toLocaleString("en-US")} requests
      {from === "recent"
        ? ", in the 15 minutes before"
        : ", on the Nodes with the Revision that it replaces"}
    </>
  );
}

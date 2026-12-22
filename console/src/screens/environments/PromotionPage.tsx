// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useCallback, useState } from "react";
import type { Client } from "../../api/client";
import { ProblemError } from "../../api/errors";
import type { PromotionDetail } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { usePrincipal, useServices } from "../../app/context";
import { liveEvery, useAPIs } from "../../app/resource";
import { approvalsText } from "../../control/approval";
import { Led } from "../../control/Findings";
import { Impact } from "../../control/Impact";
import { ClusterName, EnvironmentName, RevisionName } from "../../control/names";
import { toComparison, toRollouts } from "../../control/places";
import {
  promotionActionsOf,
  promotionRefusal,
  type PromotionAction,
} from "../../control/promotions";
import { Reject } from "../../control/Reasoned";
import { PromotionStanding } from "../../control/Standing";
import { SourceName, sourceFacts } from "../../control/source";
import { Badge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { countText } from "../../ui/count";
import { revisionText } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Json } from "../../ui/Json";
import { Link } from "../../ui/Link";
import { Page, Section } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";

type Definition = NonNullable<PromotionDetail["changes"]>[number];

/** A promotion with why it cannot be retried, once it stopped. */
interface Loaded {
  readonly promotion: PromotionDetail;
  readonly past: string | undefined;
}

/** Reads a promotion and, of one that stopped, whether a newer change followed it. */
async function readPromotion(client: Client, id: string, signal: AbortSignal): Promise<Loaded> {
  const promotion = await client.call("promotions.get", { path: { id } }, { signal });
  const { state, environment } = promotion;
  if (state !== "stopped" || environment === undefined) {
    return { promotion, past: undefined };
  }
  try {
    const input = { path: { name: environment } };
    const { promotions } = await client.call("environments.get", input, { signal });
    const last = promotions.some((one) => one.id === id);
    return { promotion, past: last ? undefined : "A newer change followed it." };
  } catch (thrown) {
    if (thrown instanceof ProblemError && thrown.status === 404) {
      return { promotion, past: `Environment ${environment} is not defined anymore.` };
    }
    throw thrown;
  }
}

/** What the buttons of a promotion say. */
const actionTexts: Readonly<Record<PromotionAction, string>> = {
  approve: "Approve",
  reject: "Reject",
  retry: "Retry",
};

/** One promotion: what it brings, who approved it, and the decisions that it waits for. */
export function PromotionPage({ id }: { id: string }) {
  const load = useCallback(
    (client: Client, signal: AbortSignal) => readPromotion(client, id, signal),
    [id],
  );
  const live = useAPIs(load, liveEvery);
  const { notices } = useServices();
  const [asked, setAsked] = useState<PromotionAction>();
  const close = () => {
    setAsked(undefined);
  };
  const done = (text: string) => {
    notices.done(text);
    close();
    live.settle();
  };
  const loaded = live.data;
  return (
    <Page
      title={`Promotion ${id}`}
      up={{ to: "/environments/promotions", text: "All promotions" }}
      actions={loaded !== undefined && <Actions loaded={loaded} onAsk={setAsked} />}
    >
      <Led what="the promotion" live={live}>
        {({ promotion }) => (
          <>
            <About promotion={promotion} />
            {promotion.impact !== undefined && <Changes promotion={promotion} />}
            {promotion.changes !== undefined && <Definitions changes={promotion.changes} />}
          </>
        )}
      </Led>
      {loaded !== undefined && asked !== undefined && (
        <Decision action={asked} promotion={loaded.promotion} onDone={done} onClose={close} />
      )}
    </Page>
  );
}

interface ActionsProps {
  readonly loaded: Loaded;
  readonly onAsk: (action: PromotionAction) => void;
}

function Actions({ loaded: { promotion, past }, onAsk }: ActionsProps) {
  const principal = usePrincipal();
  return promotionActionsOf(promotion).map((action) => (
    <Button
      key={action}
      look={action === "reject" ? "danger" : "primary"}
      refusal={past ?? promotionRefusal(promotion, action, principal)}
      onClick={() => {
        onAsk(action);
      }}
    >
      {actionTexts[action]}
    </Button>
  ));
}

/** Returns what a promotion brings, in a few words. */
function broughtText({ environment = "", digest, changes = [] }: PromotionDetail): string {
  return digest === undefined
    ? countText(changes.length, "changed definition")
    : `${revisionText(digest)} to Environment ${environment}`;
}

function About({ promotion }: { promotion: PromotionDetail }) {
  const { environment, digest, source, approvals, needs, requestedBy } = promotion;
  const { at, startedAt, updatedAt } = promotion;
  return (
    <>
      <Facts
        facts={[
          { name: "State", value: <PromotionStanding promotion={promotion} /> },
          {
            name: "Brings",
            value:
              environment === undefined || digest === undefined ? (
                broughtText(promotion)
              ) : (
                <>
                  <RevisionName digest={digest} environment={environment} /> to Environment{" "}
                  <EnvironmentName name={environment} />
                </>
              ),
          },
          ...sourceFacts(source),
          {
            name: "Approvals",
            value: (
              <>
                {needs === 0 ? "None needed" : approvalsText(approvals, needs)}
                {approvals.length > 0 && (
                  <ul className="lines">
                    {approvals.map(({ user, at: when }) => (
                      <li key={user}>
                        {user}, <Time value={when} />
                      </li>
                    ))}
                  </ul>
                )}
              </>
            ),
          },
          { name: "Retried by", value: requestedBy },
          { name: "Recorded", value: <Time value={at} /> },
          { name: "Started", value: startedAt !== undefined && <Time value={startedAt} /> },
          { name: "Updated", value: <Time value={updatedAt} /> },
        ]}
      />
      {environment !== undefined && (
        <p>
          <Link to={toRollouts({ environment })}>Rollouts of {environment}</Link>
        </p>
      )}
    </>
  );
}

/** What a promotion that awaits an approval changes in each Cluster. */
function Changes({ promotion }: { promotion: PromotionDetail }) {
  const { environment = "", digest = "", impact = [] } = promotion;
  return (
    <Section title="What it changes">
      <Table
        caption="What the Revision changes in each Cluster"
        rows={impact}
        rowKey={({ cluster }) => cluster}
        empty="The Environment has no Cluster yet, so it changes nothing now."
        columns={[
          {
            name: "Cluster",
            names: true,
            cell: ({ cluster }) => <ClusterName name={cluster} environment={environment} />,
          },
          {
            name: "Replaces",
            cell: ({ from }) =>
              from === undefined ? (
                <span className="none">Nothing, it is the first</span>
              ) : (
                <RevisionName digest={from} environment={environment} />
              ),
          },
          { name: "Impact", cell: (one) => <Impact impact={one} /> },
          {
            name: "Diff",
            cell: ({ from, cluster }) =>
              from !== undefined &&
              from !== digest && (
                <Link
                  to={toComparison({ from, fromEnvironment: environment, to: digest, environment })}
                  label={`Compare for ${cluster}`}
                >
                  Compare
                </Link>
              ),
          },
        ]}
      />
    </Section>
  );
}

/** The changes of a promotion of definitions, with the gates that each one relaxes. */
function Definitions({ changes }: { changes: readonly Definition[] }) {
  return (
    <Section title="Changed definitions">
      <Table
        caption="Changed definitions"
        rows={changes}
        rowKey={({ kind, name }) => `${kind}/${name}`}
        empty=""
        columns={[
          { name: "Definition", names: true, cell: ({ kind, name }) => `${kind} ${name}` },
          {
            name: "Relaxes",
            cell: ({ relaxes }) =>
              relaxes.length === 0 ? (
                <span className="none">Nothing</span>
              ) : (
                <ul className="lines">
                  {relaxes.map((gate) => (
                    <li key={gate}>
                      <Badge tone="warn">{gate}</Badge>
                    </li>
                  ))}
                </ul>
              ),
          },
          {
            name: "New spec",
            cell: ({ deleted, environment, cluster }) =>
              deleted === true ? (
                <Badge tone="bad">Deleted</Badge>
              ) : (
                <Json value={environment ?? cluster} />
              ),
          },
        ]}
      />
    </Section>
  );
}

interface DecisionProps {
  readonly action: PromotionAction;
  readonly promotion: PromotionDetail;
  readonly onDone: (text: string) => void;
  readonly onClose: () => void;
}

/** Asks before one of the decisions on a promotion, about the Revision that the user sees. */
function Decision({ action, promotion, onDone, onClose }: DecisionProps) {
  switch (action) {
    case "approve":
      return <Approve promotion={promotion} onDone={onDone} onClose={onClose} />;
    case "reject":
      return <RejectPromotion promotion={promotion} onDone={onDone} onClose={onClose} />;
    case "retry":
      return <Retry promotion={promotion} onDone={onDone} onClose={onClose} />;
  }
}

type DecideProps = Omit<DecisionProps, "action">;

function Approve({ promotion, onDone, onClose }: DecideProps) {
  const { id, environment, digest, source, approvals, needs } = promotion;
  const what = broughtText(promotion);
  const approve = useAction("promotions.approve", (answer) => {
    onDone(
      answer.state === "awaiting-approval"
        ? `Approved ${what}: ${approvalsText(answer.approvals, answer.needs)}.`
        : `Approved ${what}.`,
    );
  });
  const left = needs - approvals.length - 1;
  return (
    <Confirm
      title={`Approve ${what}`}
      action="Approve"
      busy={approve.busy}
      error={approve.error}
      onConfirm={() => {
        approve.run(
          { path: { id }, body: digest === undefined ? {} : { digest } },
          `Approve ${what}`,
        );
      }}
      onClose={onClose}
    >
      <Facts
        facts={[
          { name: "Revision", value: digest !== undefined && <code>{digest}</code> },
          { name: "Source", value: <SourceName source={source} /> },
        ]}
      />
      <p>
        {environment === undefined
          ? "The changed definitions take effect together"
          : `The Revision rolls out to every Cluster of Environment ${environment}, one after another`}
        {left > 0 ? `, once ${countText(left, "more approver")} approved it.` : "."}
      </p>
    </Confirm>
  );
}

function RejectPromotion({ promotion, onDone, onClose }: DecideProps) {
  const { id, digest } = promotion;
  const what = broughtText(promotion);
  const reject = useAction("promotions.reject", () => {
    onDone(`Rejected ${what}.`);
  });
  return (
    <Reject
      title={`Reject ${what}`}
      busy={reject.busy}
      error={reject.error}
      onConfirm={(reason) => {
        reject.run(
          {
            path: { id },
            body: {
              ...(digest !== undefined && { digest }),
              ...(reason !== undefined && { reason }),
            },
          },
          `Reject ${what}`,
        );
      }}
      onClose={onClose}
    >
      <p>
        {digest === undefined
          ? "The definitions stay as they are until their source changes again."
          : "The Environment keeps what it runs. The next change of its source brings a promotion of its own."}
      </p>
    </Reject>
  );
}

function Retry({ promotion, onDone, onClose }: DecideProps) {
  const { id, environment = "" } = promotion;
  const what = broughtText(promotion);
  const retry = useAction("promotions.retry", () => {
    onDone(`Retrying ${what}.`);
  });
  return (
    <Confirm
      title={`Retry ${what}`}
      action="Retry"
      busy={retry.busy}
      error={retry.error}
      onConfirm={() => {
        retry.run({ path: { id } }, `Retry ${what}`);
      }}
      onClose={onClose}
    >
      <p>
        It goes on with the Clusters of Environment {environment} that lack the Revision. Where the
        Environment requires approvals, it waits for new ones, and you cannot give one.
      </p>
    </Confirm>
  );
}

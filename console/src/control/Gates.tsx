// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { GateValue, RolloutDetail } from "../api/schema.gen";
import { StateBadge, type State } from "../ui/Badge";
import { Identified } from "../ui/Identified";
import { Time } from "../ui/Time";
import { hasEnded, isReverting } from "./rollouts";
import { Why } from "./Why";

type Result = RolloutDetail["gates"][number];

/** What each end of a gate is called. */
const outcomes: Readonly<Record<Result["outcome"], State>> = {
  passed: { tone: "ok", text: "Passed" },
  thin: { tone: "warn", text: "Too few requests to tell" },
  failed: { tone: "bad", text: "Failed" },
  "no-value": { tone: "warn", text: "No value" },
  waived: { tone: "info", text: "Waived by an operator" },
};

/** Returns what an external gate measured last, in words that follow its name. */
export function valueText({ value, holds, error }: GateValue): string {
  if (error !== undefined) {
    return `has no value: ${error}`;
  }
  if (value === undefined) {
    return "has no value yet";
  }
  return `is ${value}, which ${holds ? "holds" : "does not hold"}`;
}

/** The last values of external gates, one a line. */
function Externals({ values }: { values: readonly GateValue[] }) {
  return values.map((value) => (
    <p key={value.name} className="hint">
      <code className="wraps">{value.name}</code> <Identified text={valueText(value)} />
    </p>
  ));
}

/** Where the gates of one batch stand: what they decided, what they measure now or why none runs. */
export function BatchGate({ rollout, batch }: { rollout: RolloutDetail; batch: number }) {
  const { plan, gates, strategy, waitsFor } = rollout;
  const { dispatched = false, gateEndsAt } = plan[batch] ?? {};
  const results = gates.filter((gate) => gate.batch === batch);
  if (gateEndsAt === undefined && results.length === 0) {
    if (!dispatched) {
      return <span className="none">Not dispatched</span>;
    }
    if (strategy === "all-at-once") {
      return <span className="none">None in this strategy</span>;
    }
    const over = hasEnded(rollout) || isReverting(rollout);
    return <span className="none">{over ? "Not decided" : "Opens once every Node answered"}</span>;
  }
  return (
    <>
      {results.map((result) => (
        <Ended key={result.at} result={result} />
      ))}
      {gateEndsAt !== undefined && (
        <>
          <p>
            Until <Time value={gateEndsAt} />
          </p>
          <Externals values={waitsFor?.external ?? []} />
        </>
      )}
    </>
  );
}

/** How a gate ended, with the external values that did not hold. */
function Ended({ result: { outcome, reason, external = [] } }: { result: Result }) {
  return (
    <>
      <p>
        <StateBadge state={outcomes[outcome]} /> <Why reason={reason} />
      </p>
      <Externals values={external.filter(({ holds }) => !holds)} />
    </>
  );
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Condition } from "../api/schema.gen";
import { Badge, type Tone } from "../ui/Badge";
import { Why } from "./Why";

/** What each condition says while it holds, while it does not and while nobody can tell. */
const words: Readonly<Record<Condition["type"], Readonly<Record<Condition["status"], string>>>> = {
  Accepted: { True: "Accepted", False: "Not accepted", Unknown: "Not checked" },
  ResolvedRefs: {
    True: "References resolved",
    False: "References not resolved",
    Unknown: "References not checked",
  },
  Programmed: { True: "Programmed", False: "Not programmed", Unknown: "Not known to run" },
};

/** The reasons of a condition that does not hold yet, without anything having failed. */
const passing: Readonly<Record<string, Tone>> = {
  RolloutPending: "info",
  RolloutPaused: "warn",
};

/** Returns what a condition means for the operator. */
export function toneOf({ status, reason }: Condition): Tone {
  switch (status) {
    case "True":
      return "ok";
    case "False":
      return passing[reason] ?? "bad";
    case "Unknown":
      return "neutral";
  }
}

/** A condition in a word or two. */
function State({ condition }: { condition: Condition }) {
  const { type, status } = condition;
  return <Badge tone={toneOf(condition)}>{words[type][status]}</Badge>;
}

/** The conditions of a change in full, each with its reason and what does not hold. */
export function Conditions({ conditions }: { conditions: readonly Condition[] }) {
  return (
    <ul className="lines">
      {conditions.map((condition) => {
        const { type, status, reason, message } = condition;
        return (
          <li key={type}>
            <State condition={condition} />
            {status !== "True" && (
              <>
                {" "}
                <code>{reason}</code>
                {message !== undefined && (
                  <>
                    {" "}
                    <Why reason={message} />
                  </>
                )}
              </>
            )}
          </li>
        );
      })}
    </ul>
  );
}

/** What a condition that does not hold says in a table's cell, where its reason is not shown. */
const reasons: Readonly<Record<string, string>> = {
  RolloutPending: "Not programmed yet",
  RolloutPaused: "Rollout paused",
  NodeNack: "Refused by a Node",
  RolledBack: "Rolled back",
  RolloutFailed: "Rollout failed",
};

/**
 * The conditions of a change in a table's cell: the first that does not hold, as those after it wait
 * for it, or that all do.
 */
export function ConditionsSummary({ conditions }: { conditions: readonly Condition[] }) {
  const open = conditions.find(({ status }) => status !== "True");
  return open === undefined ? (
    <Badge tone="ok">Programmed</Badge>
  ) : (
    <Badge tone={toneOf(open)}>{reasons[open.reason] ?? words[open.type][open.status]}</Badge>
  );
}

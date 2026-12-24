// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import type { Live } from "../app/resource";
import { Loaded } from "../ui/Loaded";
import { localText } from "../ui/timeText";
import { isLeaderless, leaderless, type Finding } from "./health";

/** What the replicas' health says, one line for each finding. */
export function Findings({ findings }: { findings: readonly Finding[] }) {
  return (
    <ul className="findings">
      {findings.map(({ tone, text }) => (
        <li key={text} className={`notice ${tone}`}>
          {text}
        </li>
      ))}
    </ul>
  );
}

interface LedProps<T> {
  /** What is read, such as "the Clusters". */
  readonly what: string;
  readonly live: Live<T>;
  /** Whether the screen says in full elsewhere that no replica leads. */
  readonly brief?: boolean;
  /** Shows the answer, told whether it is stale: from before the leader was lost. */
  readonly children: (data: T, stale: boolean) => ReactNode;
}

/**
 * Shows an answer that only the leader gives. While no replica leads it says so, and the last
 * answer stays in view with the time it is from.
 */
export function Led<T>({ what, live, brief = false, children }: LedProps<T>) {
  const stale = isLeaderless(live.error);
  return (
    <>
      {stale && <Leaderless at={live.at} brief={brief} />}
      {(!stale || live.data !== undefined) && (
        <Loaded what={what} live={stale ? { ...live, error: undefined } : live}>
          {(data) => children(data, stale)}
        </Loaded>
      )}
    </>
  );
}

interface LeaderlessProps {
  /** When the last answer arrived, undefined before the first. */
  readonly at: number | undefined;
  readonly brief: boolean;
}

function Leaderless({ at, brief }: LeaderlessProps) {
  if (brief) {
    return at === undefined ? (
      <p className="empty">Not known while no replica leads.</p>
    ) : (
      <p className="hint">From {localText(at)}, as no replica leads now.</p>
    );
  }
  const { tone, text } = leaderless;
  const from = at === undefined ? "" : ` What follows is from ${localText(at)}.`;
  return (
    <div role="alert">
      <Findings findings={[{ tone, text: text + from }]} />
    </div>
  );
}

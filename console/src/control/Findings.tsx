// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ComponentProps } from "react";
import { Loaded } from "../ui/Loaded";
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

/** Shows an answer that only the leader gives, or that no replica leads. */
export function Led<T>(props: ComponentProps<typeof Loaded<T>>) {
  return isLeaderless(props.live.error) ? (
    <Findings findings={[leaderless]} />
  ) : (
    <Loaded {...props} />
  );
}

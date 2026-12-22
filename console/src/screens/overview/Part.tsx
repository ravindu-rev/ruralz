// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import type { Live } from "../../app/resource";
import { isLeaderless } from "../../control/health";
import { Link } from "../../ui/Link";
import { Loaded } from "../../ui/Loaded";
import { Section } from "../../ui/Page";

/** How many rows a part shows at once. */
export const rowsInBrief = 10;

interface PartProps<T> {
  readonly title: string;
  /** What is read, such as "the Clusters". */
  readonly what: string;
  readonly live: Live<T>;
  /** The screen that shows it in full. */
  readonly full: { readonly to: string; readonly text: string };
  readonly children: (data: T) => ReactNode;
}

/**
 * A part of Overview under its heading, with the way to the screen that shows it in full. That no
 * replica leads is told in full once, by the replicas' health.
 */
export function Part<T>({ title, what, live, full, children }: PartProps<T>) {
  return (
    <Section title={title}>
      {isLeaderless(live.error) ? (
        <p className="empty">Not known while no replica leads.</p>
      ) : (
        <Loaded what={what} live={live}>
          {children}
        </Loaded>
      )}
      <p>
        <Link to={full.to}>{full.text}</Link>
      </p>
    </Section>
  );
}

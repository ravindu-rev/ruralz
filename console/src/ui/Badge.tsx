// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";

/** What a state means for the operator. */
export type Tone = "ok" | "warn" | "bad" | "info" | "neutral";

/** A state in a word or two, whose color only repeats what the words say. */
export function Badge({ tone, children }: { tone: Tone; children: ReactNode }) {
  return <span className={`badge ${tone}`}>{children}</span>;
}

/** A state in a word or two, with what it means. */
export interface State {
  readonly tone: Tone;
  readonly text: string;
}

/** Shows a state. */
export function StateBadge({ state: { tone, text } }: { state: State }) {
  return <Badge tone={tone}>{text}</Badge>;
}

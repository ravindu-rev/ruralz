// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Environment } from "../../api/schema.gen";

/** An Environment with how many others a change passes before it. */
export interface Link {
  readonly environment: Environment;
  readonly depth: number;
}

/**
 * Orders the Environments as a change passes them: each one that takes its changes from a source,
 * by name, and under it those that promote from it. One whose predecessor the user does not see
 * stands with the first.
 */
export function chainOf(environments: readonly Environment[]): readonly Link[] {
  const all = [...environments].sort((a, b) => (a.name < b.name ? -1 : 1));
  const names = new Set(all.map(({ name }) => name));
  const from = ({ name, spec }: Environment) => {
    const before = spec.promotion?.from;
    return before !== undefined && before !== name && names.has(before) ? before : undefined;
  };
  const links: Link[] = [];
  const placed = new Set<string>();
  const place = (environment: Environment, depth: number) => {
    // A chain has no circle, but its Environments may be of two moments.
    if (placed.has(environment.name)) {
      return;
    }
    placed.add(environment.name);
    links.push({ environment, depth });
    for (const next of all) {
      if (from(next) === environment.name) {
        place(next, depth + 1);
      }
    }
  };
  for (const environment of all) {
    if (from(environment) === undefined) {
      place(environment, 0);
    }
  }
  for (const environment of all) {
    place(environment, 0);
  }
  return links;
}

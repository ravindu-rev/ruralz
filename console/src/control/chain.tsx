// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Environment } from "../api/schema.gen";
import { StateBadge } from "../ui/Badge";
import { Link } from "../ui/Link";
import { EnvironmentName } from "./names";
import { toPromotion } from "./places";
import { promotionStates } from "./promotions";

/** An Environment with how many others a change passes before it. */
export interface ChainLink {
  readonly environment: Environment;
  readonly depth: number;
}

/**
 * Orders the Environments as a change passes them: each one that takes its changes from a source,
 * by name, and under it those that promote from it. One whose predecessor the user does not see
 * stands with the first.
 */
export function chainOf(environments: readonly Environment[]): readonly ChainLink[] {
  const all = [...environments].sort((a, b) => (a.name < b.name ? -1 : 1));
  const names = new Set(all.map(({ name }) => name));
  const from = ({ name, spec }: Environment) => {
    const before = spec.promotion?.from;
    return before !== undefined && before !== name && names.has(before) ? before : undefined;
  };
  const links: ChainLink[] = [];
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

/** The name of an Environment, set in by as many steps as a change passes before it. */
export function ChainedName({ environment, depth }: ChainLink) {
  return (
    <span className="link">
      {Array.from({ length: depth }, (_, step) => (
        <span key={step} className="depth" aria-hidden="true" />
      ))}
      <EnvironmentName name={environment.name} />
    </span>
  );
}

/** Where the promotions of an Environment stand that did not end, and one that stopped. */
export function OpenPromotions({ environment: { promotions } }: { environment: Environment }) {
  if (promotions.length === 0) {
    return <span className="none">None open</span>;
  }
  return (
    <ul className="lines">
      {promotions.map(({ id, state }) => (
        <li key={id}>
          <Link to={toPromotion(id)}>
            <StateBadge state={promotionStates[state]} />
          </Link>
        </li>
      ))}
    </ul>
  );
}

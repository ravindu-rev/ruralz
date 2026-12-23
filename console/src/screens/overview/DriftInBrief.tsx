// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Drift } from "../../api/schema.gen";
import { largestPage } from "../../app/pages";
import { liveEvery, useAPI } from "../../app/resource";
import { driftKinds, severities } from "../../control/drift";
import { ClusterName, EnvironmentName } from "../../control/names";
import { StateBadge } from "../../ui/Badge";
import { numberText } from "../../ui/count";
import { Link } from "../../ui/Link";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";
import { Part } from "./Part";

/** How many places of one kind of Drift are named. */
const placesInBrief = 3;

/** Sums up the Drift by its kind, the critical ones first. */
export function DriftInBrief() {
  return (
    <Part
      title="Drift"
      what="the Drift"
      live={useAPI("drift.list", { query: { limit: largestPage } }, liveEvery)}
      full={{ to: "/drift", text: "All Drift" }}
    >
      {({ drift, next }) => (
        <>
          <Table
            caption="Drift by kind, critical first"
            rows={kindsOf(drift)}
            rowKey={({ kind, severity }) => `${severity} ${kind}`}
            empty="Nothing differs from what its sources say."
            columns={[
              {
                name: "What",
                names: true,
                cell: ({ kind, severity }) => (
                  <>
                    <StateBadge state={severities[severity]} /> {driftKinds[kind].name}
                  </>
                ),
              },
              { name: "Entries", numeric: true, cell: ({ count }) => numberText(count) },
              { name: "Where", cell: ({ places }) => <Places places={places} /> },
              {
                name: "Oldest since",
                cell: ({ since }) => since !== undefined && <Time value={since} />,
              },
            ]}
          />
          {next !== undefined && <p>These are the first {numberText(largestPage)} entries only.</p>}
        </>
      )}
    </Part>
  );
}

/** The Drift of one kind and severity. */
interface Kind {
  readonly kind: Drift["kind"];
  readonly severity: Drift["severity"];
  count: number;
  /** When the oldest entry began, as far as that is known. */
  since: string | undefined;
  /** One entry of each Cluster, Environment or replica that has some. */
  readonly places: Map<string, Drift>;
}

/** Puts the entries of a kind and severity together, in the order of the first of each. */
export function kindsOf(drift: readonly Drift[]): readonly Kind[] {
  const kinds = new Map<string, Kind>();
  for (const one of drift) {
    const { kind, severity, since } = one;
    const key = `${severity} ${kind}`;
    const found = kinds.get(key) ?? { kind, severity, count: 0, since, places: new Map() };
    kinds.set(key, found);
    found.count += 1;
    if (Date.parse(since ?? "") < Date.parse(found.since ?? "") || found.since === undefined) {
      found.since = since;
    }
    const place = one.cluster ?? one.environment ?? one.serverId ?? "";
    if (!found.places.has(place)) {
      found.places.set(place, one);
    }
  }
  return [...kinds.values()];
}

/** Where a kind of Drift was found: the first places by name, and how many others there are. */
function Places({ places }: { places: ReadonlyMap<string, Drift> }) {
  const all = [...places];
  const more = all.length - placesInBrief;
  return (
    <ul className="lines">
      {all.slice(0, placesInBrief).map(([key, { cluster, environment = "", serverId = "" }]) => (
        <li key={key}>
          {cluster !== undefined ? (
            <>
              Cluster <ClusterName name={cluster} environment={environment} />
            </>
          ) : environment !== "" ? (
            <>
              Environment <EnvironmentName name={environment} />
            </>
          ) : (
            <>
              Replica <Link to="/settings/replicas">{serverId}</Link>
            </>
          )}
        </li>
      ))}
      {more > 0 && <li>and {numberText(more)} more</li>}
    </ul>
  );
}

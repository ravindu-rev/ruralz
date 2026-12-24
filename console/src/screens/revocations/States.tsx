// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { printable } from "../../api/path";
import { revocationTypeValues, type RevocationState } from "../../api/schema.gen";
import { toCluster, toRevocations } from "../../control/places";
import { Badge, StateBadge } from "../../ui/Badge";
import { countText, numberText, shareText } from "../../ui/count";
import { Link } from "../../ui/Link";
import { Table } from "../../ui/Table";
import { ExactTime } from "../../ui/Time";
import { durationText } from "../../ui/timeText";
import { fullnessOf, kinds, maxMarkAge } from "./item";

/** How each Cluster's list stands: its sequence, its newest mark, its size and what is on it. */
export function States({ states }: { states: readonly RevocationState[] }) {
  return (
    <Table
      caption="Revocation lists by Cluster"
      rows={states}
      rowKey={({ cluster }) => cluster}
      empty="No Cluster that your roles cover has a list yet: a Cluster gets one once an online key can sign it."
      room={64}
      columns={[
        {
          name: "Cluster",
          names: true,
          cell: ({ cluster }) => <Link to={toCluster(cluster)}>{cluster}</Link>,
        },
        { name: "Sequence", cell: ({ sequence }) => numberText(sequence) },
        { name: "Newest mark", cell: (state) => <Mark state={state} /> },
        { name: "Entries", cell: (state) => <Size state={state} /> },
        { name: "By type", cell: (state) => <ByType state={state} /> },
        { name: "Keys still served", cell: (state) => <Served state={state} /> },
      ]}
    />
  );
}

/** How old the high-water mark is by which Nodes know that they lack no entry. */
function Mark({ state: { markIssuedAt, markAgeSeconds } }: { state: RevocationState }) {
  const old = markAgeSeconds > maxMarkAge;
  return (
    <>
      {durationText(markAgeSeconds * 1_000)} old{" "}
      {old && <Badge tone="bad">Over {maxMarkAge} s</Badge>}
      <p className="hint">
        Signed <ExactTime value={markIssuedAt} />
      </p>
      {old && (
        <p className="hint">
          Nodes cannot tell whether they lack an entry, and report{" "}
          <code>revocation_sequence_gap</code>.
        </p>
      )}
    </>
  );
}

/** How many entries the list holds of those it takes. */
function Size({ state }: { state: RevocationState }) {
  const { entries, cap, reservedKeys } = state;
  const fullness = fullnessOf(state);
  return (
    <>
      {shareText(entries, cap)} of {numberText(cap)}{" "}
      {fullness !== undefined && <StateBadge state={fullness} />}
      <p className="hint">{numberText(reservedKeys)} are kept for IdP keys.</p>
      {fullness?.tone === "bad" && (
        <p className="hint">
          A cut-off of a subject still takes the place of the entries for its tokens.
        </p>
      )}
    </>
  );
}

/** How many entries of each type there are, each leading to them. */
function ByType({ state: { cluster, byType } }: { state: RevocationState }) {
  const held = revocationTypeValues.filter((type) => (byType[type] ?? 0) > 0);
  return held.length === 0 ? (
    <span className="none">None</span>
  ) : (
    <ul className="lines">
      {held.map((type) => (
        <li key={type}>
          <Link to={toRevocations({ cluster, type })}>
            {countText(byType[type] ?? 0, ...kinds[type].nouns)}
          </Link>
        </li>
      ))}
    </ul>
  );
}

/** The revoked keys that their issuers go on serving, so that they sign tokens still. */
function Served({ state: { keysServed } }: { state: RevocationState }) {
  return keysServed.length === 0 ? (
    <span className="none">None</span>
  ) : (
    <ul className="lines">
      {keysServed.map(({ entryId, kid, issuer, nodes }) => (
        <li key={entryId}>
          <Badge tone="bad">Served</Badge> <code className="wraps">{printable(kid)}</code> by{" "}
          <code className="wraps">{printable(issuer)}</code>, as{" "}
          {countText(nodes, "connected Node")} see
          {nodes === 1 ? "s" : ""}
        </li>
      ))}
    </ul>
  );
}

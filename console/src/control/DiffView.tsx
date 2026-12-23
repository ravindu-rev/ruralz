// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import { printable } from "../api/path";
import { Badge, type Tone } from "../ui/Badge";
import { Table, useMore } from "../ui/Table";
import {
  chainText,
  diffOf,
  fieldText,
  grantsCapability,
  summaryText,
  type EffectiveChange,
  type FieldChange,
  type Operation,
  type ResourceChange,
} from "./diff";
import { Impact } from "./Impact";

/** The signs of ruralz bundle diff, and what assistive technology reads in place of each. */
const signs: Readonly<Record<Operation, readonly [sign: string, word: string]>> = {
  add: ["+", "Added"],
  remove: ["-", "Removed"],
  replace: ["~", "Changed"],
  move: [">", "Moved"],
};

/** What happened to a resource. */
const changes: Readonly<Record<ResourceChange["change"], readonly [tone: Tone, text: string]>> = {
  modified: ["info", "Modified"],
  added: ["ok", "Added"],
  removed: ["bad", "Removed"],
};

/** What changes from one Revision to another: the resources, the Filter Chains and their impact. */
export function DiffView({ document }: { document: Readonly<Record<string, unknown>> }) {
  const diff = diffOf(document);
  if (diff === undefined) {
    return (
      <p className="notice info">
        This diff is in a format of another release, which this Ruralz Console does not show.
      </p>
    );
  }
  const { resources, effective, summary } = diff;
  return (
    <>
      <p>{summaryText(diff)}</p>
      <p>
        Impact:{" "}
        <Impact
          impact={{ impacts: summary.impact, grantsCapability: resources.some(grantsCapability) }}
        />
      </p>
      {resources.length > 0 && <Resources changes={resources} />}
      {effective.length > 0 && <Chains changes={effective} />}
    </>
  );
}

/** A change after its sign. */
function Signed({ op, children }: { op: Operation; children: ReactNode }) {
  const [sign, word] = signs[op];
  return (
    <span className={`change ${op}`}>
      <span aria-hidden="true">{sign}</span>
      <span className="hidden">{word}</span> <code className="wraps">{children}</code>
    </span>
  );
}

function Resources({ changes: all }: { changes: readonly ResourceChange[] }) {
  const { shown, more } = useMore(all);
  return (
    <>
      <ul className="changes" aria-label="Changed resources">
        {shown.map((change) => (
          <li key={`${change.kind}/${change.name}`}>
            <Resource change={change} />
          </li>
        ))}
      </ul>
      {more}
    </>
  );
}

function Resource({ change }: { change: ResourceChange }) {
  const { kind, name, source, impact, ops = [] } = change;
  const [tone, text] = changes[change.change];
  return (
    <>
      <p className="finding">
        <Badge tone={tone}>{text}</Badge>{" "}
        <strong>
          {kind} {printable(name)}
        </strong>{" "}
        {source !== undefined && <code>{printable(source)}</code>}{" "}
        <span>
          Impact:{" "}
          <Impact impact={{ impacts: impact, grantsCapability: grantsCapability(change) }} />
        </span>
      </p>
      {ops.length > 0 && <Fields changes={ops} />}
    </>
  );
}

function Fields({ changes: all }: { changes: readonly FieldChange[] }) {
  const { shown, more } = useMore(all);
  return (
    <>
      <ul className="lines">
        {shown.map((change, index) => (
          <li key={index}>
            <Signed op={change.op}>{fieldText(change)}</Signed>
          </li>
        ))}
      </ul>
      {more}
    </>
  );
}

/** The Policies that run, or run no more, for each Route, which one Gateway Policy may change for all. */
function Chains({ changes: all }: { changes: readonly EffectiveChange[] }) {
  const { shown, more } = useMore(all.map((change, index) => ({ ...change, index })));
  return (
    <>
      <h3>Filter Chains</h3>
      <Table
        caption="Changes of the Filter Chains"
        rows={shown}
        rowKey={({ index }) => String(index)}
        empty=""
        columns={[
          { name: "Route", names: true, cell: ({ route }) => printable(route) },
          {
            name: "Phase",
            cell: ({ phase, leg }) => (
              <>
                <code>{phase}</code>
                {leg !== undefined && <> of leg {printable(leg)}</>}
              </>
            ),
          },
          {
            name: "Policy",
            cell: (change) => <Signed op={change.op}>{chainText(change)}</Signed>,
          },
        ]}
      />
      {more}
    </>
  );
}

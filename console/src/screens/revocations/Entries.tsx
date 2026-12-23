// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { printable } from "../../api/path";
import type { Revocation, RevocationItem, RevocationState } from "../../api/schema.gen";
import { toCluster } from "../../control/places";
import { Badge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { countText, numberText } from "../../ui/count";
import { Digest } from "../../ui/Digest";
import { Identified } from "../../ui/Identified";
import { Link } from "../../ui/Link";
import { Table } from "../../ui/Table";
import { ExactTime, Time } from "../../ui/Time";
import { kinds } from "./item";

interface EntriesProps {
  readonly entries: readonly Revocation[];
  /** The lists that the entries are on. */
  readonly states: readonly RevocationState[];
  /** Whether only some types are shown. */
  readonly filtered: boolean;
  /** Called to revoke the credential of an entry in another Cluster. */
  readonly onAdd: (entry: Revocation) => void;
  readonly onRemove: (entry: Revocation) => void;
}

/** The credentials that Nodes refuse, by Cluster and in each the newest first. */
export function Entries({ entries, states, filtered, onAdd, onRemove }: EntriesProps) {
  return (
    <Table
      caption="Entries by Cluster, newest first"
      rows={entries}
      rowKey={({ id }) => id}
      empty={filtered ? "No entry is of this type." : "No credential is revoked."}
      room={76}
      columns={[
        {
          name: "Credential",
          names: true,
          cell: ({ id, item }) => (
            <div className="credential">
              <Credential item={item} /> <Seen nodes={nodesThatSee(states, id)} />
            </div>
          ),
        },
        {
          name: "Cluster",
          cell: ({ cluster, sequence }) => (
            <>
              <Link to={toCluster(cluster)}>{cluster}</Link>
              <p className="hint">
                Sequence <span className="whole">{numberText(sequence)}</span>
              </p>
            </>
          ),
        },
        {
          name: "Reason",
          cell: ({ reason }) => (
            <span className="wraps">
              <Identified text={reason} />
            </span>
          ),
        },
        {
          name: "Added",
          cell: ({ createdAt, createdBy }) => (
            <>
              <Time value={createdAt} />
              <p className="hint wraps">
                By <By who={createdBy} />
              </p>
            </>
          ),
        },
        { name: "Ends", cell: (entry) => <Ends entry={entry} /> },
      ]}
      actions={(entry) => (
        <>
          {states.some(({ cluster }) => cluster !== entry.cluster) && (
            <Button
              look="quiet"
              label={`Revoke elsewhere: ${nameOf(entry.item)}`}
              onClick={() => {
                onAdd(entry);
              }}
            >
              Revoke elsewhere
            </Button>
          )}
          {entry.item.type === "key" && (
            <Button
              look="quiet"
              label={`Remove ${nameOf(entry.item)} of Cluster ${entry.cluster}`}
              onClick={() => {
                onRemove(entry);
              }}
            >
              Remove
            </Button>
          )}
        </>
      )}
    />
  );
}

/** Returns how many connected Nodes still see the key of an entry in its issuer's JWKS. */
export function nodesThatSee(states: readonly RevocationState[], id: string): number {
  return (
    states.flatMap(({ keysServed }) => keysServed).find(({ entryId }) => entryId === id)?.nodes ?? 0
  );
}

/** Says that an issuer still serves a revoked key. */
function Seen({ nodes }: { nodes: number }) {
  return nodes > 0 && <Badge tone="bad">Still served to {countText(nodes, "Node")}</Badge>;
}

/** Names what an item revokes in a few words, within the sentence of a button or a message. */
export function nameOf(item: RevocationItem): string {
  const [name] = kinds[item.type].nouns;
  switch (item.type) {
    case "jwt":
      return `${name} ${printable(item.jti)}`;
    case "subject":
      return `${name} ${printable(item.subject)}`;
    case "key":
      return `${name} ${printable(item.kid)}`;
    case "api-key":
      return `${name} ${printable(item.hash)}`;
    case "basic":
      return `${name} ${printable(item.username)}`;
    case "certificate":
      return `${name} ${printable(item.serial)}`;
  }
}

/** What an item revokes. */
export function Credential({ item }: { item: RevocationItem }) {
  const { name } = kinds[item.type];
  const code = (text: string) => <code className="wraps">{printable(text)}</code>;
  switch (item.type) {
    case "jwt":
      return (
        <>
          {name} {code(item.jti)}
          <p className="hint">
            Of {code(item.issuer)}
            {item.subject !== undefined && <>, subject {code(item.subject)}</>}
          </p>
        </>
      );
    case "subject":
      return (
        <>
          {name} {code(item.subject)}
          <p className="hint">
            Of {code(item.issuer)}
            {item.cutOff !== undefined && (
              <>
                , tokens issued before <ExactTime value={item.cutOff} />
              </>
            )}
          </p>
        </>
      );
    case "key":
      return (
        <>
          {name} {code(item.kid)}
          <p className="hint">Of {code(item.issuer)}</p>
        </>
      );
    case "api-key":
      return (
        <>
          {name} <Digest value={item.hash} what="the hash of the API key" />
        </>
      );
    case "basic":
      return (
        <>
          {name} {code(item.username)}
        </>
      );
    case "certificate":
      return (
        <>
          {name} {code(item.serial)}
          <p className="hint">Of {code(item.issuer)}</p>
        </>
      );
  }
}

/** Who added an entry. */
function By({ who: { kind, name } }: { who: Revocation["createdBy"] }) {
  switch (kind) {
    case "system":
      return "Ruralz Control, for a revoked Node";
    case "token":
      return (
        <>
          API token <Identified text={name} />
        </>
      );
    default:
      return <Identified text={name} />;
  }
}

/** When an entry ends by itself, or what ends it. */
function Ends({ entry: { expiresAt, item } }: { entry: Revocation }) {
  if (expiresAt !== undefined) {
    return <Time value={expiresAt} />;
  }
  return item.type === "key"
    ? "Once you remove it, or no Node saw the key for 30 hours"
    : "Once no Revision that can reach a Node holds it";
}

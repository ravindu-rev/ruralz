// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { Answer } from "../../api/client";
import { urlOf } from "../../api/client";
import {
  auditActionValues,
  type AuditEntry,
  type AuditRecord,
  type Verification,
} from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { useLocation, useServices } from "../../app/context";
import { usePages } from "../../app/pages";
import { pathOf } from "../../app/router";
import { Badge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { Digest } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Failure } from "../../ui/Failure";
import { Form, SelectField, TextField } from "../../ui/Form";
import { Identified } from "../../ui/Identified";
import { Listed } from "../../ui/Loaded";
import { Page } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { ExactTime, Time } from "../../ui/Time";
import { fromLocalInput, toLocalInput, utcText } from "../../ui/timeText";

/** How long reading and hashing the whole log may take, in milliseconds (target). */
const verifyTimeout = 10 * 60_000;

/** The kind that the list puts behind the name of an actor, which the log holds apart. */
const shownKind = / \([a-z-]+\)$/;

/** What selects entries, as it stands in the address. */
interface Selected {
  readonly action: string;
  readonly actor: string;
  readonly since: string;
  readonly until: string;
}

/** Reads the selection from the address. */
function selectedOf(search: string): Selected {
  const params = new URLSearchParams(search);
  const text = (name: keyof Selected) => params.get(name) ?? "";
  return {
    action: text("action"),
    actor: text("actor"),
    since: text("since"),
    until: text("until"),
  };
}

/** Returns the selection as the operations take it, without what is empty. */
function queryOf(selected: Selected): Partial<Selected> {
  return Object.fromEntries(Object.entries(selected).filter(([, value]) => value !== ""));
}

/** Takes the entries out of a page. */
function entriesOf(page: Answer<"audit.list">): readonly AuditEntry[] {
  return page.entries;
}

/** The committed audit entries, newest first, with their verification and export. */
export function AuditLog() {
  const { search } = useLocation();
  const selected = selectedOf(search);
  const query = queryOf(selected);
  const list = usePages("audit.list", { query }, entriesOf);
  const [verified, setVerified] = useState<Verification>();
  const verify = useAction("audit.verify", setVerified, { timeout: verifyTimeout });
  return (
    <Page
      title="Audit log"
      actions={
        <>
          <Button busy={list.busy} onClick={list.refresh}>
            Refresh
          </Button>
          <Button
            busy={verify.busy}
            onClick={() => {
              setVerified(undefined);
              verify.run({}, "Verify the audit log");
            }}
          >
            Verify the chain
          </Button>
          <a className="button" href={urlOf("audit.export", { query })} download="audit.ndjson">
            Export
          </a>
        </>
      }
    >
      <div role="status">
        {verify.busy && <p className="notice info">Reading and hashing every entry…</p>}
        {verified !== undefined && <Verified result={verified} />}
      </div>
      {verify.error !== undefined && <Failure error={verify.error} title="Verifying failed" />}
      <Filter key={search} selected={selected} />
      <Listed what="the audit log" live={list} more="There are older entries.">
        {(entries) => (
          <Table
            caption="Audit entries, newest first"
            rows={entries}
            rowKey={({ seq }) => String(seq)}
            rowName={({ seq }) => `entry ${seq}`}
            empty="No entry matches."
            room={78}
            columns={[
              { name: "Time", cell: ({ at }) => <ExactTime value={at} /> },
              { name: "Action", names: true, cell: ({ entry }) => <code>{entry.action}</code> },
              { name: "Actor", cell: ({ entry: { actor } }) => <Actor actor={actor} /> },
              { name: "Target", cell: ({ entry }) => <Identified text={entry.target ?? ""} /> },
              {
                name: "Result",
                cell: ({ entry }) =>
                  entry.result === "success" ? (
                    <Badge tone="ok">Success</Badge>
                  ) : (
                    <Badge tone="bad">Failure</Badge>
                  ),
              },
            ]}
            details={(entry) => <Details entry={entry} />}
          />
        )}
      </Listed>
    </Page>
  );
}

/** The fields that select entries, applied together. */
function Filter({ selected }: { selected: Selected }) {
  const { router } = useServices();
  const [action, setAction] = useState(selected.action);
  const [actor, setActor] = useState(selected.actor);
  const [since, setSince] = useState(toLocalInput(selected.since));
  const [until, setUntil] = useState(toLocalInput(selected.until));
  const from = fromLocalInput(since);
  const to = fromLocalInput(until);
  return (
    <Form
      label="Filter the audit log"
      errors={{
        until: from !== "" && to !== "" && to <= from ? "This is not after the start." : undefined,
      }}
      onSubmit={() => {
        const name = actor.trim().replace(shownKind, "");
        router.navigate(pathOf(["audit"], { action, actor: name, since: from, until: to }));
      }}
    >
      <div className="row">
        <SelectField
          name="action"
          label="Action"
          value={action}
          onChange={setAction}
          options={[
            { value: "", text: "Any action" },
            ...[...auditActionValues].sort().map((name) => ({ value: name, text: name })),
          ]}
        />
        <TextField name="actor" label="Actor, whole name" value={actor} onChange={setActor} />
        <TextField
          name="since"
          label="From"
          type="datetime-local"
          value={since}
          onChange={setSince}
        />
        <div className="row">
          <TextField
            name="until"
            label="Before"
            type="datetime-local"
            value={until}
            onChange={setUntil}
          />
          <div className="buttons">
            <Button type="submit" look="primary">
              Filter
            </Button>
            <Button
              onClick={() => {
                router.navigate(pathOf(["audit"]));
              }}
            >
              Clear
            </Button>
          </div>
        </div>
      </div>
    </Form>
  );
}

interface ActorProps {
  readonly actor: AuditRecord["actor"];
  /** Whether a user is told with its kind too. */
  readonly full?: boolean;
}

/**
 * Who acted. A user stands alone and any other actor with its kind, as a field manager of
 * Kubernetes chooses its own name, which may be a user's.
 */
function Actor({ actor: { kind, name }, full = false }: ActorProps) {
  const who = name === "" ? "Not named" : name;
  return <Identified text={kind === "user" && !full ? who : `${who} (${kind})`} />;
}

/** Everything an entry records. */
function Details({ entry: { seq, index, at, sealed, entry } }: { entry: AuditEntry }) {
  return (
    <Facts
      facts={[
        { name: "Sequence number", value: seq },
        { name: "Raft index", value: index },
        { name: "Committed", value: <UTCTime value={at} /> },
        { name: "Recorded", value: <UTCTime value={entry.time} /> },
        { name: "Chain", value: sealed ? "Sealed in a segment" : "Not sealed yet" },
        { name: "Actor", value: <Actor actor={entry.actor} full /> },
        { name: "Role", value: entry.role },
        { name: "Client address", value: entry.source },
        {
          name: "Target",
          value: entry.target !== undefined && <Identified text={entry.target} />,
        },
        {
          name: "Digests",
          value: entry.digests !== undefined && entry.digests.length > 0 && (
            <ul className="lines">
              {entry.digests.map((digest) => (
                <li key={digest}>
                  <Digest value={digest} what="the digest" />
                </li>
              ))}
            </ul>
          ),
        },
      ]}
    />
  );
}

/** A time with its value in UTC, by which the logs of other systems are searched. */
function UTCTime({ value }: { value: string }) {
  return (
    <>
      <Time value={value} />, {utcText(Date.parse(value))}
    </>
  );
}

/** What verifying the chain found. */
function Verified({ result }: { result: Verification }) {
  const { ok, segments, entries, firstSeq = 0, lastSeq = 0, head, problems } = result;
  const extent = `${entries} entries, from ${firstSeq} to ${lastSeq}, ${segments} sealed segments`;
  return ok ? (
    <div className="notice ok">
      <div>
        <p>The chain is intact: {extent}.</p>
        {head !== undefined && (
          <p>
            Head <Digest value={head} what="the head's digest" />
          </p>
        )}
      </div>
    </div>
  ) : (
    <div className="notice bad">
      <div>
        <strong>The chain is broken.</strong> {extent}.
        <ul>
          {problems.map((problem) => (
            <li key={problem}>{problem}</li>
          ))}
        </ul>
      </div>
    </div>
  );
}

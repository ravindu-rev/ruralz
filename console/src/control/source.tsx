// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { printable } from "../api/path";
import type { Author, Source } from "../api/schema.gen";
import { Badge } from "../ui/Badge";
import { CopyButton } from "../ui/Copy";
import type { Fact } from "../ui/Facts";
import { Time } from "../ui/Time";

const sha256 = "sha256:";

/** The length of the prefix that a commit ID or a digest is shown by. */
const shown = 12;

/** Returns the first digits of a commit ID, or of the digest that stands in place of one. */
export function refText(ref: string): string {
  return (ref.startsWith(sha256) ? ref.slice(sha256.length) : ref).slice(0, shown);
}

/** What a change is, by the kind of its source. */
const kinds: Readonly<Record<Source["kind"], string>> = {
  git: "Commit",
  push: "Push",
  crd: "Kubernetes objects",
};

/** Returns what SourceName shows as plain text, for where nothing else can stand. */
export function sourceText({ kind, name, ref, subject }: Source): string {
  const text = `${kinds[kind]} ${refText(ref)}`;
  switch (kind) {
    case "git":
      return subject === undefined ? text : `${text} ${printable(subject)}`;
    case "push":
      return `${text} by ${printable(name)}`;
    case "crd":
      return `${text} of namespace ${printable(name)}`;
  }
}

/** The change that something came with, on one line. */
export function SourceName({ source: { kind, name, ref, subject } }: { source: Source }) {
  return (
    <span title={ref}>
      {kinds[kind]} <code>{refText(ref)}</code>
      {kind === "git" && subject !== undefined && <> {printable(subject)}</>}
      {kind === "push" && <> by {printable(name)}</>}
      {kind === "crd" && <> of namespace {printable(name)}</>}
    </span>
  );
}

/** Returns what there is to tell of the change that something came with. */
export function sourceFacts(source: Source): readonly Fact[] {
  const { kind, name, path, ref, time, authors = [] } = source;
  return [
    {
      name: "Source",
      value: (
        <>
          <SourceName source={source} />{" "}
          <CopyButton text={ref} what={kind === "git" ? "the commit ID" : "the source's digest"} />
        </>
      ),
    },
    { name: "Repository", value: kind === "git" && <code>{printable(name)}</code> },
    { name: "Directory", value: path !== undefined && <code>{printable(path)}</code> },
    { name: "Time of the change", value: <Time value={time} /> },
    { name: "Authors", value: <Authors authors={authors} kind={kind} /> },
  ];
}

/** Returns who an author is: a user of Ruralz Console, or who the source names. */
export function authorText({ user, name = "", email = "" }: Author, kind: Source["kind"]): string {
  if (user !== undefined) {
    return user;
  }
  const who = printable(email === "" ? name : `${name} <${email}>`.trim());
  if (who === "") {
    return "unknown";
  }
  return kind === "crd" ? `field manager ${who}` : who;
}

/**
 * Who authored a change. An author that the source only names, as a commit without a signature or
 * an object's field manager does, may be anyone.
 */
function Authors({ authors, kind }: { authors: readonly Author[]; kind: Source["kind"] }) {
  return authors.length === 0 ? (
    <span className="none">None named</span>
  ) : (
    <ul className="lines">
      {authors.map((author, index) => (
        <li key={index}>
          {authorText(author, kind)}{" "}
          {author.verified === true ? (
            <Badge tone="ok">Verified</Badge>
          ) : (
            <Badge tone="warn">Not verified</Badge>
          )}
        </li>
      ))}
    </ul>
  );
}

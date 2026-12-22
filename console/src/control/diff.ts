// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { pathText, printable, valueText } from "../api/path";
import type { ImpactClass } from "../api/schema.gen";
import { countText } from "../ui/count";

/** The format of the diff documents that the Console reads. */
const format = "ruralz.diff.v1";

/** What happens to a field, a resource or a Policy of a Filter Chain. */
export type Operation = "add" | "remove" | "replace" | "move";

/** One change of a resource's fields; a place in a list counts from 0. */
export interface FieldChange {
  readonly op: Operation;
  readonly path: readonly unknown[];
  /** What was there, missing for an addition. */
  readonly from?: unknown;
  /** What is there, missing for a removal. */
  readonly to?: unknown;
}

/** One resource that differs between two Revisions. */
export interface ResourceChange {
  readonly kind: string;
  readonly name: string;
  readonly change: "modified" | "added" | "removed";
  /** The file that defines it, where the diff was made from files. */
  readonly source?: string;
  readonly impact: readonly ImpactClass[];
  readonly flags?: readonly string[];
  /** The fields that change, of a modified one only. */
  readonly ops?: readonly FieldChange[];
}

/** One change of the Policies that run for a Route in a Phase. */
export interface EffectiveChange {
  readonly route: string;
  readonly phase: string;
  readonly leg?: string;
  readonly op: Exclude<Operation, "replace">;
  readonly policy: string;
  readonly filterClass: string;
  /** The Policy it runs after, missing for the first. */
  readonly after?: string;
}

/** A ruralz.diff.v1 document, as far as the Console shows it. */
export interface Diff {
  readonly format: typeof format;
  readonly resources: readonly ResourceChange[];
  readonly effective: readonly EffectiveChange[];
  readonly summary: {
    readonly changed: number;
    readonly added: number;
    readonly removed: number;
    readonly modified: number;
    readonly routeChainsChanged: number;
    readonly impact: readonly ImpactClass[];
  };
}

/** Returns a diff document of the format the Console knows, or undefined for another one. */
export function diffOf(document: Readonly<Record<string, unknown>>): Diff | undefined {
  return document["format"] === format ? (document as unknown as Diff) : undefined;
}

/** Reports whether a change gives a Plugin a Capability. */
export function grantsCapability({ flags = [] }: ResourceChange): boolean {
  return flags.includes("capabilityGrant");
}

/** Counts what changes, as ruralz bundle diff does. */
export function summaryText({ summary }: Diff): string {
  const { changed, added, removed, modified, routeChainsChanged } = summary;
  if (changed === 0) {
    return "No resource changed.";
  }
  const kinds = [
    ...(added === 0 ? [] : [`${added} added`]),
    ...(removed === 0 ? [] : [`${removed} removed`]),
    ...(modified === 0 ? [] : [`${modified} modified`]),
  ];
  const chains =
    routeChainsChanged === 0 ? "" : ` ${countText(routeChainsChanged, "Route chain")} changed.`;
  return `${countText(changed, "resource")} changed: ${kinds.join(", ")}.${chains}`;
}

/** Writes a change of a field as ruralz bundle diff does, without its symbol. */
export function fieldText({ op, path, from, to }: FieldChange): string {
  const field = pathText(path);
  const alone = (value: unknown) => (shows(path, value) ? field : `${field}: ${valueText(value)}`);
  switch (op) {
    case "add":
      return alone(to);
    case "remove":
      return alone(from);
    case "replace":
      return `${field}: ${valueText(from)} -> ${valueText(to)}`;
    case "move":
      return `${field}: position ${Number(from) + 1} -> ${Number(to) + 1}`;
  }
}

/** Writes a change of a Filter Chain as ruralz bundle diff does, without its symbol. */
export function chainText({ policy, filterClass, after }: EffectiveChange): string {
  const place = after === undefined ? "first" : `after ${printable(after)}`;
  return `${printable(policy)} (${filterClass}, ${place})`;
}

/** Reports whether a path already shows the value it leads to, as that of a set's element does. */
function shows(path: readonly unknown[], value: unknown): boolean {
  const last = path.at(-1);
  if (typeof last !== "object" || last === null) {
    return false;
  }
  const [key] = Object.keys(last);
  if (key === "item") {
    return true;
  }
  // An entry that holds nothing but its key.
  return (
    typeof value === "object" &&
    value !== null &&
    Object.keys(value).length === 1 &&
    key !== undefined &&
    key in value
  );
}

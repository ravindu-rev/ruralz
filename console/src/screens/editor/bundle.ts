// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Client } from "../../api/client";
import type { BundleFiles } from "../../api/schema.gen";
import type { Content, Edit } from "../../app/drafts";
import type { State } from "../../ui/Badge";
import { read } from "./content";

/** A Bundle that is open in the editor: its files at one commit, and what the user makes of them. */
export interface OpenBundle {
  readonly environment: string;
  readonly at: BundleFiles;
  readonly edits: ReadonlyMap<string, Edit>;
  /** Edits it further. */
  readonly change: (next: (edits: ReadonlyMap<string, Edit>) => ReadonlyMap<string, Edit>) => void;
}

/**
 * Reports whether the edit leaves a file at a path, undefined where only the API can tell, as the
 * list of the files is cut short.
 */
export function isTaken({ at, edits }: OpenBundle, path: string): boolean | undefined {
  const edit = edits.get(path);
  if (edit !== undefined) {
    return edit.is !== undefined;
  }
  return at.files.some((file) => file.path === path) || (at.truncated === true ? undefined : false);
}

/** Returns the file that the commit has at a path where the edit leaves none; fails for another. */
export async function vacate(
  client: Client,
  bundle: OpenBundle,
  path: string,
): Promise<Content | undefined> {
  const edit = bundle.edits.get(path);
  if (isTaken(bundle, path) === undefined) {
    const { environment, at } = bundle;
    const was = await read(client, { environment, commit: at.commit, path });
    if (was !== undefined) {
      throw new Error(`The Bundle has a file ${path} already.`);
    }
  }
  return edit?.was;
}

/** Returns what an edit does to a file, undefined for a file that it leaves as it is. */
export function editState(edit: Edit | undefined): State | undefined {
  if (edit === undefined) {
    return undefined;
  }
  if (edit.contested === true) {
    return { tone: "bad", text: "Changed on the branch too" };
  }
  if (edit.is === undefined) {
    return { tone: "warn", text: "Deleted" };
  }
  return edit.was === undefined ? { tone: "ok", text: "Added" } : { tone: "info", text: "Edited" };
}

/** Compares two paths name by name, which keeps the files of a directory together. */
export function comparePaths(one: string, other: string): number {
  const [names, others] = [one.split("/"), other.split("/")];
  for (let n = 0; n < Math.min(names.length, others.length); n += 1) {
    const [a = "", b = ""] = [names[n], others[n]];
    if (a !== b) {
      return a < b ? -1 : 1;
    }
  }
  return names.length - others.length;
}

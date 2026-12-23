// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Answer, Client } from "../../api/client";
import { ProblemError } from "../../api/errors";
import type { EditedFile } from "../../api/schema.gen";
import type { Content, Draft, Edit } from "../../app/drafts";
import { overText, sizeText } from "../../ui/count";

/** The most bytes the body of a request with an edit holds (target). */
export const maxEdit = 8 << 20;

/** How many bytes are encoded at a time, as many as a call takes arguments. */
const chunk = 0x8000;

/** Returns what a file holds, as the API answered it. */
export function contentOf({ text, base64 = "" }: Answer<"changes.file">): Content {
  return text === undefined ? { base64 } : { text };
}

/** Returns what bytes hold: text where they are UTF-8, with a byte order mark as it is. */
export function decoded(bytes: Uint8Array): Content {
  try {
    return { text: new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(bytes) };
  } catch {
    let binary = "";
    for (let at = 0; at < bytes.length; at += chunk) {
      binary += String.fromCharCode(...bytes.subarray(at, at + chunk));
    }
    return { base64: btoa(binary) };
  }
}

/** Returns the bytes of a file. */
export function encoded(content: Content): Uint8Array<ArrayBuffer> {
  if ("text" in content) {
    return new TextEncoder().encode(content.text);
  }
  return Uint8Array.from(atob(content.base64), (byte) => byte.charCodeAt(0));
}

/** Returns how many bytes a file holds. */
export function bytesOf(content: Content): number {
  if ("text" in content) {
    return new Blob([content.text]).size;
  }
  const { base64 } = content;
  return (base64.length / 4) * 3 - (/=*$/.exec(base64)?.[0].length ?? 0);
}

/** Returns why a file of a size is no part of an edit. */
export function sizeRefusal(bytes: number): string | undefined {
  return bytes > maxEdit
    ? `An edit holds at most ${sizeText(maxEdit)}, and this file ${overText(bytes, maxEdit)}.`
    : undefined;
}

/** Returns the text of a file that a text field can edit, undefined for any other one. */
export function editableText(content: Content): string | undefined {
  return "text" in content && !content.text.includes("\0") && bytesOf(content) <= maxEdit
    ? content.text
    : undefined;
}

/** Reports whether two files hold the same, or neither is there. */
export function same(one: Content | undefined, other: Content | undefined): boolean {
  if (one === undefined || other === undefined) {
    return one === other;
  }
  return "text" in one
    ? "text" in other && one.text === other.text
    : "base64" in other && one.base64 === other.base64;
}

/** Returns the edit of files as the API takes it, in the order of their paths. */
export function editedFiles(edits: ReadonlyMap<string, Edit>): EditedFile[] {
  return pathsOf(edits).map((path): EditedFile => {
    const is = edits.get(path)?.is;
    return is === undefined ? { path, delete: true } : { path, ...is };
  });
}

/** Returns the paths of the files that an edit changes, in order. */
export function pathsOf(edits: ReadonlyMap<string, Edit>): string[] {
  return [...edits.keys()].sort((a, b) => (a < b ? -1 : 1));
}

/** Returns an edit after one more change of a file; one that is as it was is no longer changed. */
export function changed(
  edits: ReadonlyMap<string, Edit>,
  path: string,
  was: Content | undefined,
  is: Content | undefined,
): Map<string, Edit> {
  const next = new Map(edits);
  if (same(was, is)) {
    next.delete(path);
  } else {
    next.set(path, { was, is, contested: edits.get(path)?.contested ?? false });
  }
  return next;
}

/** Where a file is: in the Bundle of an Environment at a commit. */
interface FileAt {
  readonly environment: string;
  readonly commit: string;
  readonly path: string;
}

/** Reads a file of a Bundle, undefined where the commit has none. */
export async function read(client: Client, query: FileAt): Promise<Content | undefined> {
  try {
    return contentOf(await client.call("changes.file", { query }));
  } catch (thrown) {
    if (thrown instanceof ProblemError && thrown.status === 404) {
      return undefined;
    }
    throw thrown;
  }
}

/**
 * Moves an edit to the newest commit of the tracked branch. A file that the branch changed as the
 * edit does is no longer edited, and one that it changed in another way is contested.
 */
export async function moved(
  client: Client,
  environment: string,
  edits: ReadonlyMap<string, Edit>,
): Promise<Draft> {
  const { commit } = await client.call("changes.files", { query: { environment } });
  const next = new Map<string, Edit>();
  for (const [path, { was, is, contested = false }] of edits) {
    const now = await read(client, { environment, commit, path });
    if (!same(now, is)) {
      next.set(path, { was: now, is, contested: contested || !same(now, was) });
    }
  }
  return { base: commit, edits: next };
}

/** Returns why no file of a Bundle has a path, undefined for one that may. */
export function pathRefusal(path: string): string | undefined {
  if (path === "") {
    return "Enter a path, such as routes/orders.yaml.";
  }
  if (/[\\\p{Cc}]/u.test(path)) {
    return "A path holds no backslash and no control character.";
  }
  const names = path.split("/");
  if (names.some((name) => name === "" || name === "." || name === "..")) {
    return "Enter it from the Bundle's directory on, such as routes/orders.yaml.";
  }
  if (names.some((name) => name.toLowerCase() === ".git")) {
    return "Git keeps .git to itself.";
  }
  return undefined;
}

/** Returns how the lines of a text end, undefined where some end one way and some the other. */
export function endingOf(text: string): "\n" | "\r\n" | undefined {
  const returns = text.split("\r").length - 1;
  if (returns === 0) {
    return "\n";
  }
  const both = text.split("\r\n").length - 1;
  return returns === both && both === text.split("\n").length - 1 ? "\r\n" : undefined;
}

/** Returns a text as a text field holds it, each line ended by a line feed. */
export function toField(text: string): string {
  return text.replaceAll(/\r\n?/g, "\n");
}

/** Returns a text out of a text field, with the lines ended as those of the file are. */
export function fromField(text: string, file: string): string {
  return endingOf(file) === "\r\n" ? text.replaceAll("\n", "\r\n") : text;
}

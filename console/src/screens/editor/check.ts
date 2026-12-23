// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useCallback, useMemo, useState } from "react";
import type { Client } from "../../api/client";
import type { CheckedChange, Diagnostic } from "../../api/schema.gen";
import type { Edit } from "../../app/drafts";
import { useAPIs } from "../../app/resource";
import { useSettled } from "../../app/settled";
import { countText, sizeText } from "../../ui/count";
import type { OpenBundle } from "./bundle";
import { editedFiles, maxEdit } from "./content";

/** How long typing pauses before an edit is checked, in milliseconds (target). */
export const checkAfter = 1_000;

/** The longest a check waits for its answer, as it may fetch artifacts, in milliseconds (target). */
const checkTimeout = 120_000;

/** What the names around the files of an edit and its message take of a request's body at most. */
const around = 64 << 10;

/** What a check of an edit found. */
interface Checked {
  readonly answer: CheckedChange;
  /** Whether it fetched the artifacts too. */
  readonly online: boolean;
}

/** The check of an edit, which follows it. */
export interface Check {
  /** The newest answer, of an earlier state of the edit while a check of this one is due or runs. */
  readonly last: Checked | undefined;
  /** Whether the answer for the edit as it is has yet to come. */
  readonly due: boolean;
  readonly error: Error | undefined;
  /** Why the edit cannot be sent. */
  readonly tooLarge: string | undefined;
  /** Checks the edit as it is once more, its artifacts too. */
  readonly fetch: () => void;
  /** Whether a check with the artifacts is due or runs. */
  readonly fetching: boolean;
  /** Checks the edit again, now and in a moment. */
  readonly again: () => void;
}

/** Checks a Bundle when it is opened, and its edit each time that typing pauses. */
export function useCheck({ environment, at, edits }: OpenBundle): Check {
  const { commit } = at;
  const settled = useSettled(edits, checkAfter);
  const [asked, setAsked] = useState<ReadonlyMap<string, Edit>>();
  const online = asked === settled;
  const files = useMemo(() => editedFiles(settled), [settled]);
  const tooLarge = useMemo(
    () =>
      new Blob([JSON.stringify(files)]).size + around > maxEdit
        ? `The edit holds more than the ${sizeText(maxEdit)} that Ruralz Control takes.`
        : undefined,
    [files],
  );
  const load = useCallback(
    async (client: Client, signal: AbortSignal): Promise<Checked | undefined> => {
      if (tooLarge !== undefined) {
        return undefined;
      }
      const body = {
        environment,
        base: commit,
        ...(files.length > 0 && { files }),
        ...(online && { online }),
      };
      const options = { signal, timeout: checkTimeout };
      return { answer: await client.call("changes.validate", { body }, options), online };
    },
    [environment, commit, files, online, tooLarge],
  );
  const { data, error, busy, settle } = useAPIs(load);
  const [last, setLast] = useState<Checked>();
  if (data !== undefined && data !== last) {
    setLast(data);
  }
  const due = settled !== edits || busy;
  return {
    last,
    due,
    error,
    tooLarge,
    fetch: () => {
      setAsked(edits);
    },
    fetching: asked === edits && due,
    again: settle,
  };
}

/** Counts what a check found, empty for nothing. */
export function foundText(diagnostics: readonly Diagnostic[]): string {
  const errors = diagnostics.filter(({ severity }) => severity === "error").length;
  const warnings = diagnostics.length - errors;
  return [
    ...(errors > 0 ? [countText(errors, "error")] : []),
    ...(warnings > 0 ? [countText(warnings, "warning")] : []),
  ].join(", ");
}

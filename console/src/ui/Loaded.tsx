// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import type { LivePages } from "../app/pages";
import type { Live } from "../app/resource";
import { Button } from "./Button";
import { Failure } from "./Failure";
import { More } from "./Table";
import { localText } from "./timeText";

/** Says that something is being read, once that takes long enough to notice. */
export function Loading({ what }: { what: string }) {
  return (
    <p className="loading" role="status">
      Reading {what}…
    </p>
  );
}

interface LoadedProps<T> {
  /** What is read, such as "the replicas". */
  readonly what: string;
  readonly live: Live<T>;
  readonly children: (data: T) => ReactNode;
}

/**
 * Shows an answer of the API, or that it is read, or why it could not be. An answer whose refresh
 * failed stays, with the time it is from.
 */
export function Loaded<T>({ what, live, children }: LoadedProps<T>) {
  const { data, error, at, busy, refresh } = live;
  return (
    <>
      {error !== undefined && (
        <Failure
          error={error}
          title={
            at === undefined
              ? `Reading ${what} failed`
              : `Reading ${what} failed, this is from ${localText(at)}`
          }
        >
          <Button busy={busy} onClick={refresh}>
            Try again
          </Button>
        </Failure>
      )}
      {data === undefined && error === undefined && <Loading what={what} />}
      {data !== undefined && children(data)}
    </>
  );
}

interface ListedProps<T> {
  /** What is read, such as "the Rollouts". */
  readonly what: string;
  readonly live: LivePages<T>;
  /** What to say beside the button that reads on. */
  readonly more?: string;
  readonly children: (items: readonly T[]) => ReactNode;
}

/** Shows a list that the API answers in pages, with a button that reads the next one. */
export function Listed<T>({ what, live, more = "There are more.", children }: ListedProps<T>) {
  return (
    <Loaded what={what} live={live}>
      {({ items, next }) => (
        <>
          {children(items)}
          {next !== undefined && (
            <More
              text={live.error === undefined ? more : "The last read failed, as said above."}
              busy={live.reading}
              onMore={live.more}
            />
          )}
        </>
      )}
    </Loaded>
  );
}

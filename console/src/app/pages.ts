// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useMemo } from "react";
import type { Answer, Input } from "../api/client";
import { asError } from "../api/errors";
import type { OperationName, OperationTypes } from "../api/schema.gen";
import { useClient } from "./context";
import { Store, useStore } from "./store";

/** One page of a list that the API pages with a cursor. */
export interface Page<T> {
  readonly items: readonly T[];
  /** The cursor of the next page, undefined on the last. */
  readonly next: string | undefined;
}

/** The pages read so far. */
export interface PagesSnapshot<T> extends Page<T> {
  /** Why the newest request failed, undefined after an answer. */
  readonly error: Error | undefined;
  /** Whether a request is running. */
  readonly busy: boolean;
  /** Whether the first page has arrived. */
  readonly loaded: boolean;
}

/**
 * A list of the API that is read page by page while a component shows it: the first page at once,
 * another with more. A failed page keeps the ones before it, and more tries it again.
 */
export class Pages<T> extends Store<PagesSnapshot<T>> {
  readonly #load: (cursor: string | undefined, signal: AbortSignal) => Promise<Page<T>>;
  #abort: AbortController | undefined;

  constructor(load: (cursor: string | undefined, signal: AbortSignal) => Promise<Page<T>>) {
    super({ items: [], next: undefined, error: undefined, busy: true, loaded: false });
    this.#load = load;
  }

  /** Reads the list again from its first page. */
  readonly refresh = (): void => {
    void this.#request(undefined);
  };

  /** Reads the next page, or the first one again after it failed. */
  readonly more = (): void => {
    void this.#request(this.getSnapshot().next);
  };

  protected override started(): void {
    this.refresh();
  }

  protected override stopped(): void {
    this.#abort?.abort();
    this.#abort = undefined;
  }

  async #request(cursor: string | undefined): Promise<void> {
    this.#abort?.abort();
    const abort = new AbortController();
    this.#abort = abort;
    const before = this.getSnapshot();
    this.publish({ ...before, error: undefined, busy: true });
    try {
      const page = await this.#load(cursor, abort.signal);
      if (abort.signal.aborted) {
        return;
      }
      this.publish({
        items: cursor === undefined ? page.items : [...before.items, ...page.items],
        next: page.next,
        error: undefined,
        busy: false,
        loaded: true,
      });
    } catch (thrown) {
      if (!abort.signal.aborted) {
        this.publish({ ...before, error: asError(thrown), busy: false });
      }
    }
  }
}

/** The operations that answer a list page by page. */
export type PagedName = {
  [O in OperationName]: OperationTypes[O] extends {
    query: { cursor?: string };
    answer: { next?: string };
  }
    ? O
    : never;
}[OperationName];

/** What selects the entries of a paged list, its query without the cursor. */
export type Filter<O extends PagedName> = Omit<OperationTypes[O]["query"], "cursor">;

/** The pages of a list with how to read more of it. */
export type LivePages<T> = PagesSnapshot<T> & Pick<Pages<T>, "refresh" | "more">;

/**
 * Reads a paged list while the component is shown, from its first page again when the filter
 * changes. items takes the entries out of an answer and is the same function on every render.
 */
export function usePages<O extends PagedName, T>(
  name: O,
  filter: Filter<O>,
  items: (answer: Answer<O>) => readonly T[],
): LivePages<T> {
  const client = useClient();
  const key = JSON.stringify(filter);
  const pages = useMemo(
    () =>
      new Pages<T>(async (cursor, signal) => {
        const query = {
          ...(JSON.parse(key) as Filter<O>),
          ...(cursor !== undefined && { cursor }),
        };
        const answer = await client.call(name, { query } as unknown as Input<O>, { signal });
        return { items: items(answer), next: (answer as { next?: string }).next };
      }),
    [client, name, key, items],
  );
  return { ...useStore(pages), refresh: pages.refresh, more: pages.more };
}

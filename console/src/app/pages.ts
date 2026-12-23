// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useMemo } from "react";
import type { Answer, Client, Input } from "../api/client";
import type { OperationName, OperationTypes } from "../api/schema.gen";
import { useClient } from "./context";
import { Resource, type Live } from "./resource";
import { useStore } from "./store";

/** One page of a list that the API pages with a cursor. */
export interface Page<T> {
  readonly items: readonly T[];
  /** The cursor of the next page, undefined on the last. */
  readonly next: string | undefined;
}

/** The first pages of a list, as one. */
export interface List<T> extends Page<T> {
  /** How many pages were read. */
  readonly pages: number;
}

/** Reads the page after a cursor, the first one without. */
type LoadPage<T> = (cursor: string | undefined, signal: AbortSignal) => Promise<Page<T>>;

/** The largest page the API answers, for a list that is read whole. */
export const largestPage = 1_000;

/**
 * A list of the API that is read page by page: the first page at once, and another with more. What
 * reads it again, a poll or a change made to it, reads as many pages as are shown, so the list
 * stays one that Ruralz Control answered, without an entry twice or left out.
 */
export class Pages<T> {
  readonly resource: Resource<List<T>>;
  #wanted = 1;
  /** Whether the next request reads only the page after those that are shown. */
  #onward = false;

  constructor(load: LoadPage<T>, every?: number) {
    this.resource = new Resource((signal) => this.#read(load, signal), every);
  }

  /** How many pages the user asked for, more than are shown while the next one is read. */
  get wanted(): number {
    return this.#wanted;
  }

  /** Reads the page after those that are shown. */
  readonly more = (): void => {
    const shown = this.resource.getSnapshot().data;
    this.#wanted = (shown?.pages ?? 0) + 1;
    this.#onward = true;
    this.resource.refresh();
  };

  async #read(load: LoadPage<T>, signal: AbortSignal): Promise<List<T>> {
    const shown = this.resource.getSnapshot().data;
    const onward = this.#onward && shown?.next !== undefined;
    this.#onward = false;
    let list: List<T> = onward ? shown : { items: [], next: undefined, pages: 0 };
    do {
      const { items, next } = await load(list.next, signal);
      list = { items: [...list.items, ...items], next, pages: list.pages + 1 };
    } while (list.next !== undefined && list.pages < this.#wanted);
    return list;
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

/** What an operation answers a page of, without the page: its path parameters and its filter. */
export type PagedInput<O extends PagedName> = Omit<Input<O>, "query"> & {
  readonly query?: Omit<OperationTypes[O]["query"], "cursor" | "limit">;
};

/** The pages of a list with how to read them again and more of them. */
export type LivePages<T> = Live<List<T>> &
  Pick<Pages<T>, "more"> & {
    /** Whether a page that is not shown yet is read. */
    readonly reading: boolean;
  };

/**
 * Reads a paged list while the component is shown, again every so many milliseconds when asked to,
 * and from its first page when the input changes. items takes the entries out of an answer and is
 * the same function on every render.
 */
export function usePages<O extends PagedName, T>(
  name: O,
  input: PagedInput<O>,
  items: (answer: Answer<O>) => readonly T[],
  every?: number,
): LivePages<T> {
  const client = useClient();
  const key = JSON.stringify(input);
  const pages = useMemo(() => {
    const asked = JSON.parse(key) as PagedInput<O>;
    return new Pages<T>(
      (cursor, signal) => pageOf(client, name, asked, items, cursor, signal),
      every,
    );
  }, [client, name, key, items, every]);
  const { resource, more } = pages;
  const shown = useStore(resource);
  return {
    ...shown,
    refresh: resource.refresh,
    settle: resource.settle,
    more,
    reading: shown.busy && (shown.data?.pages ?? 0) < pages.wanted,
  };
}

/** Reads one page of a list. */
async function pageOf<O extends PagedName, T>(
  client: Client,
  name: O,
  input: PagedInput<O>,
  items: (answer: Answer<O>) => readonly T[],
  cursor: string | undefined,
  signal: AbortSignal,
  limit?: number,
): Promise<Page<T>> {
  const query = {
    ...input.query,
    ...(cursor !== undefined && { cursor }),
    ...(limit !== undefined && { limit }),
  };
  const answer = await client.call(name, { ...input, query } as unknown as Input<O>, { signal });
  return { items: items(answer), next: (answer as { next?: string }).next };
}

/** Reads every page of a list, for one whose entries only make sense together. */
export async function readAll<O extends PagedName, T>(
  client: Client,
  name: O,
  input: PagedInput<O>,
  items: (answer: Answer<O>) => readonly T[],
  signal: AbortSignal,
): Promise<readonly T[]> {
  const all: T[] = [];
  let cursor: string | undefined;
  do {
    const page = await pageOf(client, name, input, items, cursor, signal, largestPage);
    all.push(...page.items);
    cursor = page.next;
  } while (cursor !== undefined);
  return all;
}

/** Reads every page of a list while the component is shown, again every so many milliseconds. */
export function useAll<O extends PagedName, T>(
  name: O,
  input: PagedInput<O>,
  items: (answer: Answer<O>) => readonly T[],
  every?: number,
): Live<readonly T[]> {
  const client = useClient();
  const key = JSON.stringify(input);
  const resource = useMemo(() => {
    const asked = JSON.parse(key) as PagedInput<O>;
    return new Resource((signal) => readAll(client, name, asked, items, signal), every);
  }, [client, name, key, items, every]);
  return { ...useStore(resource), refresh: resource.refresh, settle: resource.settle };
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useMemo } from "react";
import type { Answer, Client, Input } from "../api/client";
import { ProblemError, asError, isTransient } from "../api/errors";
import type { OperationName } from "../api/schema.gen";
import { useClient } from "./context";
import { Store, useStore } from "./store";

/** How often what changes by itself is read again, in milliseconds (target). */
export const liveEvery = 10_000;

/** The wait after the first of several failures, in milliseconds (target). */
export const retryAfterFailure = 2_000;

/** The longest wait between two tries, in milliseconds (target). */
export const maxBackoff = 60_000;

/**
 * How soon after a write a list is read a second time, in milliseconds (target): a follower
 * answers a read from its own state, which may trail the leader that committed the write.
 */
export const settleAfter = 1_000;

/**
 * How long after a write a failure that may pass is not shown but tried again, in milliseconds
 * (target), as while another replica takes over the lead.
 */
export const settleLimit = 10_000;

/** What a resource holds at one moment. */
export interface Snapshot<T> {
  /** The newest answer, which stays while a refresh runs or fails. */
  readonly data: T | undefined;
  /** Why the newest request failed, undefined after an answer. */
  readonly error: Error | undefined;
  /** Whether a request is running. */
  readonly busy: boolean;
  /** When data arrived, in milliseconds since 1970. */
  readonly at: number | undefined;
}

/**
 * An answer of the API that is read while a component shows it, again every so often when asked
 * to, and after a failure that may pass with a wait that doubles up to maxBackoff and that a
 * Retry-After extends. A hidden tab sends nothing; one shown again catches up. The request is
 * cancelled when nobody shows the answer anymore, and none follows, not even after a write that
 * ends later.
 */
export class Resource<T> extends Store<Snapshot<T>> {
  readonly #load: (signal: AbortSignal) => Promise<T>;
  readonly #every: number | undefined;
  #abort: AbortController | undefined;
  #timer: ReturnType<typeof setTimeout> | undefined;
  /** When the next request is due, in milliseconds since 1970. */
  #due: number | undefined;
  #failures = 0;
  /** Whether a second read follows the next answer. */
  #again = false;
  /** Until when a failure that may pass is not shown, in milliseconds since 1970. */
  #settled = 0;

  constructor(load: (signal: AbortSignal) => Promise<T>, every?: number) {
    super({ data: undefined, error: undefined, busy: true, at: undefined });
    this.#load = load;
    this.#every = every;
  }

  /** Reads the answer now. */
  readonly refresh = (): void => {
    if (this.shown) {
      void this.#request();
    }
  };

  /** Reads the answer now and once more after settleAfter, for the time after a write. */
  readonly settle = (): void => {
    this.#again = true;
    this.#settled = Date.now() + settleLimit;
    this.refresh();
  };

  protected override started(): void {
    document.addEventListener("visibilitychange", this.#visibility);
    void this.#request();
  }

  protected override stopped(): void {
    document.removeEventListener("visibilitychange", this.#visibility);
    clearTimeout(this.#timer);
    this.#abort?.abort();
    this.#abort = undefined;
    this.#due = undefined;
  }

  async #request(): Promise<void> {
    clearTimeout(this.#timer);
    this.#due = undefined;
    this.#abort?.abort();
    const abort = new AbortController();
    this.#abort = abort;
    const { data, error, at } = this.getSnapshot();
    this.publish({ data, error, at, busy: true });
    try {
      const answer = await this.#load(abort.signal);
      if (abort.signal.aborted) {
        return;
      }
      this.#failures = 0;
      this.publish({ data: answer, error: undefined, busy: false, at: Date.now() });
    } catch (thrown) {
      if (abort.signal.aborted) {
        return;
      }
      const failure = asError(thrown);
      if (isTransient(failure) && Date.now() < this.#settled) {
        this.#schedule(settleAfter);
        return;
      }
      this.#failures += 1;
      this.publish({ data, at, error: failure, busy: false });
    }
    this.#schedule(this.#wait());
  }

  /** Returns the wait until the next request, or undefined for none. */
  #wait(): number | undefined {
    const { error } = this.getSnapshot();
    if (error === undefined) {
      if (this.#again) {
        this.#again = false;
        return settleAfter;
      }
      return this.#every;
    }
    if (!isTransient(error)) {
      return undefined;
    }
    const asked = error instanceof ProblemError ? (error.retryAfter ?? 0) : 0;
    return Math.max(asked, Math.min(retryAfterFailure * 2 ** (this.#failures - 1), maxBackoff));
  }

  #schedule(wait: number | undefined): void {
    this.#due = wait === undefined ? undefined : Date.now() + wait;
    this.#arm();
  }

  /** Sets the timer of a due request, but in a hidden tab. */
  #arm(): void {
    clearTimeout(this.#timer);
    if (this.#due === undefined || document.visibilityState === "hidden") {
      return;
    }
    this.#timer = setTimeout(
      () => {
        void this.#request();
      },
      Math.max(0, this.#due - Date.now()),
    );
  }

  readonly #visibility = (): void => {
    this.#arm();
  };
}

/** A snapshot with how to read it again. */
export type Live<T> = Snapshot<T> & Pick<Resource<T>, "refresh" | "settle">;

/** Reads an operation while the component is shown, again every so many milliseconds. */
export function useAPI<O extends OperationName>(
  name: O,
  input: Input<O>,
  every?: number,
): Live<Answer<O>> {
  const client = useClient();
  const key = JSON.stringify(input);
  const resource = useMemo(() => read(client, name, key, every), [client, name, key, every]);
  return { ...useStore(resource), refresh: resource.refresh, settle: resource.settle };
}

/**
 * Reads what several operations answer as one thing while the component is shown, again every so
 * many milliseconds. load is the same function on every render.
 */
export function useAPIs<T>(
  load: (client: Client, signal: AbortSignal) => Promise<T>,
  every?: number,
): Live<T> {
  const client = useClient();
  const resource = useMemo(
    () => new Resource((signal) => load(client, signal), every),
    [client, load, every],
  );
  return { ...useStore(resource), refresh: resource.refresh, settle: resource.settle };
}

/** Returns the resource of an operation, whose input is given as JSON. */
function read<O extends OperationName>(
  client: Client,
  name: O,
  input: string,
  every: number | undefined,
): Resource<Answer<O>> {
  return new Resource(
    (signal) => client.call(name, JSON.parse(input) as Input<O>, { signal }),
    every,
  );
}

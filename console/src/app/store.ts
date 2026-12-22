// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useSyncExternalStore } from "react";

/**
 * State outside the component tree that components subscribe to with useStore. A subclass starts
 * its work with the first subscriber and stops it with the last.
 */
export abstract class Store<S> {
  #snapshot: S;
  readonly #listeners = new Set<() => void>();

  protected constructor(initial: S) {
    this.#snapshot = initial;
  }

  /** Subscribes a listener to changes and returns how to end that. */
  readonly subscribe = (listener: () => void): (() => void) => {
    this.#listeners.add(listener);
    if (this.#listeners.size === 1) {
      this.started();
    }
    return () => {
      if (this.#listeners.delete(listener) && this.#listeners.size === 0) {
        this.stopped();
      }
    };
  };

  /** Whether a component shows the state. */
  protected get shown(): boolean {
    return this.#listeners.size > 0;
  }

  /** Returns the current state, the same object until it changes. */
  readonly getSnapshot = (): S => this.#snapshot;

  /** Sets the state and tells the subscribers. */
  protected publish(snapshot: S): void {
    this.#snapshot = snapshot;
    for (const listener of this.#listeners) {
      listener();
    }
  }

  /** Called with the first subscriber. */
  protected started(): void {
    // A store without work of its own has nothing to start.
  }

  /** Called after the last subscriber left. */
  protected stopped(): void {
    // A store without work of its own has nothing to stop.
  }
}

/** Returns a store's state and renders the component again when it changes. */
export function useStore<S>(store: Store<S>): S {
  return useSyncExternalStore(store.subscribe, store.getSnapshot);
}

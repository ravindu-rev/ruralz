// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { Store } from "./store";

/** How often the times that say how long ago something was are read again, in milliseconds. */
const tick = 1_000;

/**
 * How far the server's clock must move from what is known of it to count, in milliseconds: a
 * Date header is whole seconds old by the time it is read, and that must not shake the times.
 */
const tolerance = 5_000;

/**
 * The server's current time in milliseconds since 1970, for the components that say how long ago
 * or how far away something is. The browser's clock runs it, and the Date header of the answers
 * corrects it, as the times they hold are the server's.
 */
export class Clock extends Store<number> {
  #timer: ReturnType<typeof setInterval> | undefined;
  /** How far the server's clock is ahead of the browser's, in milliseconds. */
  #ahead = 0;

  constructor() {
    super(Date.now());
  }

  /** Takes the server's time from an answer that just arrived. */
  readonly sync = (server: number): void => {
    const ahead = server - Date.now();
    if (Math.abs(ahead - this.#ahead) > tolerance) {
      this.#ahead = ahead;
      this.#publish();
    }
  };

  protected override started(): void {
    this.#publish();
    this.#timer = setInterval(() => {
      if (document.visibilityState !== "hidden") {
        this.#publish();
      }
    }, tick);
  }

  protected override stopped(): void {
    clearInterval(this.#timer);
  }

  #publish(): void {
    this.publish(Date.now() + this.#ahead);
  }
}

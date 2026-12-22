// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { Store } from "./store";

/** How long a session lasts without input in any tab, in milliseconds (target). */
export const idleLimit = 30 * 60_000;

/** How long before the end the user is warned, in milliseconds (target). */
export const idleWarning = 2 * 60_000;

/** How often input is written down for the other tabs, in milliseconds. */
const touchEvery = 5_000;

/** Where the tabs of a browser share the time of the last input. */
const key = "ruralz-console-input";

/** The events that count as input. */
const inputs = ["keydown", "pointerdown", "pointermove", "wheel"] as const;

/**
 * Watches for input while a user is signed in, across the browser's tabs, and calls onIdle once
 * there was none for idleLimit. Its state is how long that still takes, in milliseconds and every
 * second again, for the last idleWarning before it, and undefined earlier.
 */
export class Activity extends Store<number | undefined> {
  /** Called when the limit passed. */
  onIdle: (() => void) | undefined;
  #timer: ReturnType<typeof setTimeout> | undefined;

  constructor() {
    super(undefined);
  }

  /** Writes down that there is input now. */
  readonly touch = (): void => {
    window.localStorage.setItem(key, String(Date.now()));
    this.#arm();
  };

  /** Reports whether the limit passed, as when a browser is opened again the next day. */
  expired(): boolean {
    return Date.now() >= this.#last() + idleLimit;
  }

  protected override started(): void {
    for (const input of inputs) {
      window.addEventListener(input, this.#input, { capture: true, passive: true });
    }
    window.addEventListener("storage", this.#arm);
    this.#arm();
  }

  protected override stopped(): void {
    for (const input of inputs) {
      window.removeEventListener(input, this.#input, { capture: true });
    }
    window.removeEventListener("storage", this.#arm);
    clearTimeout(this.#timer);
    this.publish(undefined);
  }

  /** Returns the time of the last input in any tab, which starts now without one that passed. */
  #last(): number {
    const now = Date.now();
    const at = Number(window.localStorage.getItem(key) ?? Number.NaN);
    if (at <= now) {
      return at;
    }
    window.localStorage.setItem(key, String(now));
    return now;
  }

  readonly #input = (): void => {
    if (this.getSnapshot() !== undefined || Date.now() - this.#last() >= touchEvery) {
      this.touch();
    }
  };

  /** Tells how long is left once that is little, or the end, and waits for the next change. */
  readonly #arm = (): void => {
    clearTimeout(this.#timer);
    const left = this.#last() + idleLimit - Date.now();
    if (left <= 0) {
      this.onIdle?.();
      return;
    }
    const warned = left <= idleWarning;
    if (this.getSnapshot() !== (warned ? left : undefined)) {
      this.publish(warned ? left : undefined);
    }
    this.#timer = setTimeout(this.#arm, warned ? left % 1_000 || 1_000 : left - idleWarning);
  };
}

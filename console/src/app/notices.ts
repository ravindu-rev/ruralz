// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { Store } from "./store";

/** What the user is told about the last thing they did. */
export interface NoticeState {
  readonly text: string;
  readonly tone: "ok" | "bad";
}

/**
 * The one message above a screen, which says that an action was done or failed. It stays until
 * the next one, until it is dismissed or until the user moves on, never for a time only.
 */
export class Notices extends Store<NoticeState | undefined> {
  constructor() {
    super(undefined);
  }

  /** Tells that something was done. */
  readonly done = (text: string): void => {
    this.publish({ text, tone: "ok" });
  };

  /** Tells that something failed outside a form or dialog, which show their own failures. */
  readonly failed = (text: string): void => {
    this.publish({ text, tone: "bad" });
  };

  /** Removes the message. */
  readonly clear = (): void => {
    if (this.getSnapshot() !== undefined) {
      this.publish(undefined);
    }
  };
}

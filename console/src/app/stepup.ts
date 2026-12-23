// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { ProblemError } from "../api/errors";
import { Store } from "./store";

/** The question for a TOTP code, while there is one. */
export interface Question {
  /** What the code confirms, such as "Delete user alice". */
  readonly label: string;
  /** Whether the API refused the previous code. */
  readonly refused: boolean;
  /** Whether a code was given and the operation runs with it. */
  readonly busy: boolean;
}

/** The user closed the question for a code, so the operation did not run. */
export class Cancelled extends Error {
  override readonly name = "Cancelled";
}

/**
 * Runs the operations that need a fresh TOTP code. It asks for one before an operation the
 * registry marks and when an answer asks for one, runs the operation with it, and asks again
 * while the API refuses the code, which it does with one that was used before.
 */
export class StepUp extends Store<Question | undefined> {
  #answer: { resolve: (code: string) => void; reject: (reason: Error) => void } | undefined;

  constructor() {
    super(undefined);
  }

  /** Calls an operation, with a code when it needs one; rejects with Cancelled for no code. */
  async run<T>(label: string, needed: boolean, call: (totp?: string) => Promise<T>): Promise<T> {
    let code: string | undefined;
    try {
      if (needed) {
        code = await this.#ask(label, false);
      }
      for (;;) {
        try {
          return await (code === undefined ? call() : call(code));
        } catch (thrown) {
          if (!(thrown instanceof ProblemError && thrown.stepUp)) {
            throw thrown;
          }
          code = await this.#ask(label, code !== undefined);
        }
      }
    } finally {
      if (this.getSnapshot() !== undefined) {
        this.publish(undefined);
      }
    }
  }

  /** Answers the question with a code. */
  readonly submit = (code: string): void => {
    const question = this.getSnapshot();
    if (question !== undefined && !question.busy) {
      this.publish({ ...question, busy: true });
      this.#answer?.resolve(code);
    }
  };

  /** Closes the question without a code, unless the operation already runs. */
  readonly cancel = (): void => {
    if (this.getSnapshot()?.busy === false) {
      this.#answer?.reject(new Cancelled("No code was given."));
    }
  };

  #ask(label: string, refused: boolean): Promise<string> {
    return new Promise((resolve, reject) => {
      this.#answer = { resolve, reject };
      this.publish({ label, refused, busy: false });
    });
  }
}

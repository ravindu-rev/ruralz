// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import { asError } from "../api/errors";

/** Work that takes a moment, as a button starts it. */
export interface Task<A extends readonly unknown[]> {
  /** Starts the work, unless it runs. */
  readonly run: (...args: A) => void;
  readonly busy: boolean;
  /** Why it failed the last time. */
  readonly error: Error | undefined;
}

/** Returns how to start work that is no single call of the API, such as reading several files. */
export function useTask<A extends readonly unknown[]>(
  work: (...args: A) => Promise<void>,
): Task<A> {
  const [state, setState] = useState<Omit<Task<A>, "run">>({ busy: false, error: undefined });
  const start = async (args: A): Promise<void> => {
    setState({ busy: true, error: undefined });
    try {
      await work(...args);
      setState({ busy: false, error: undefined });
    } catch (thrown) {
      setState({ busy: false, error: asError(thrown) });
    }
  };
  return {
    ...state,
    run: (...args) => {
      if (!state.busy) {
        void start(args);
      }
    },
  };
}

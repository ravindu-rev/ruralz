// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { Answer, CallOptions, Input } from "../api/client";
import { asError } from "../api/errors";
import { operations, type OperationName } from "../api/schema.gen";
import { useServices } from "./context";
import { Cancelled } from "./stepup";

/** A write of the API as a form or a button runs it. */
export interface Action<O extends OperationName> {
  /** Calls the operation; label says what a TOTP code would confirm. */
  readonly run: (input: Input<O>, label: string) => void;
  /** Whether the call runs, during which run does nothing. */
  readonly busy: boolean;
  /** Why the last call failed. */
  readonly error: Error | undefined;
}

/** How an action treats what the operation answers. */
interface ActionOptions extends Pick<CallOptions, "timeout"> {
  /**
   * Takes a refusal that is an answer of its own, as of a revert that is recorded and waits for an
   * approval, and returns whether it did, in which case it is no error.
   */
  readonly takes?: (error: Error) => boolean;
}

/**
 * Returns how to run an operation, with a TOTP code when it needs one, and calls done with its
 * answer. A call runs to its end when the component goes away, as a write cannot be taken back.
 */
export function useAction<O extends OperationName>(
  name: O,
  done: (answer: Answer<O>) => void,
  { takes, ...options }: ActionOptions = {},
): Action<O> {
  const { client, stepUp } = useServices();
  const [state, setState] = useState<Pick<Action<O>, "busy" | "error">>({
    busy: false,
    error: undefined,
  });
  const call = async (input: Input<O>, label: string): Promise<void> => {
    setState({ busy: true, error: undefined });
    try {
      const answer = await stepUp.run(label, operations[name].stepUp, (totp) =>
        client.call(name, input, totp === undefined ? options : { ...options, totp }),
      );
      setState({ busy: false, error: undefined });
      done(answer);
    } catch (thrown) {
      const error = asError(thrown);
      const settled = error instanceof Cancelled || takes?.(error) === true;
      setState({ busy: false, error: settled ? undefined : error });
    }
  };
  return {
    ...state,
    run: (input, label) => {
      if (!state.busy) {
        void call(input, label);
      }
    },
  };
}

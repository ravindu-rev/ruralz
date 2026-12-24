// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { Component, type ReactNode } from "react";
import { asError } from "../api/errors";
import { Button } from "./Button";
import { Failure } from "./Failure";

interface ErrorBoundaryProps {
  readonly children: ReactNode;
  /** The place that is shown; moving to another one tries again. */
  readonly place: string;
}

interface ErrorBoundaryState {
  readonly error: Error | undefined;
  readonly place: string;
}

/** Keeps a defect in one screen from taking the rest of the Console with it. */
export class ErrorBoundary extends Component<ErrorBoundaryProps, ErrorBoundaryState> {
  override state: ErrorBoundaryState = { error: undefined, place: this.props.place };

  static getDerivedStateFromError(thrown: unknown): Partial<ErrorBoundaryState> {
    return { error: asError(thrown) };
  }

  static getDerivedStateFromProps(
    props: ErrorBoundaryProps,
    state: ErrorBoundaryState,
  ): ErrorBoundaryState | null {
    return props.place === state.place ? null : { error: undefined, place: props.place };
  }

  override render(): ReactNode {
    const { error } = this.state;
    if (error === undefined) {
      return this.props.children;
    }
    return (
      <Failure error={error} title="This screen failed, which is a defect of Ruralz Console">
        <Button
          onClick={() => {
            this.setState({ error: undefined });
          }}
        >
          Show it again
        </Button>
      </Failure>
    );
  }
}

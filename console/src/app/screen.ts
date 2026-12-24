// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ComponentType } from "react";
import type { OperationName } from "../api/schema.gen";

/** What a screen gets from the shell that shows it. */
export interface ScreenProps {
  /** The path segments after the screen's own, such as ["tokens"] at /access/tokens. */
  readonly rest: readonly string[];
}

/** The parts of the navigation, in their order. */
export const groups = ["Delivery", "Fleet", "Security", "Operations"] as const;

/**
 * One screen of the Console, a module of its own under src/screens. The shell shows it at its
 * path and in the navigation to a user who may call one of the operations it reads.
 */
export interface Screen {
  /** The first segment of its path, empty for the one at the Console's root. */
  readonly path: string;
  readonly title: string;
  readonly group?: (typeof groups)[number];
  /** The operations it reads: a user who may call none of them does not see it. */
  readonly reads: readonly OperationName[];
  readonly Component: ComponentType<ScreenProps>;
}

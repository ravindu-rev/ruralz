// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import { useServices } from "../app/context";
import { hrefOf } from "../app/router";

interface LinkProps {
  /** The path without the Console's base, such as /audit. */
  readonly to: string;
  readonly children: ReactNode;
  readonly className?: string;
  /** The accessible name where the text alone says too little, starting with the text. */
  readonly label?: string;
  /** Whether it leads to the place that is shown. */
  readonly current?: boolean;
}

/** A link within the Console, which moves there without loading the page again. */
export function Link({ to, children, className, label, current = false }: LinkProps) {
  const { router, notices } = useServices();
  return (
    <a
      href={hrefOf(to)}
      className={className}
      aria-label={label}
      aria-current={current ? "page" : undefined}
      onClick={(event) => {
        // A click that asks for a new tab or window is the browser's.
        if (
          event.button === 0 &&
          !event.metaKey &&
          !event.ctrlKey &&
          !event.shiftKey &&
          !event.altKey
        ) {
          event.preventDefault();
          notices.clear();
          router.navigate(to);
        }
      }}
    >
      {children}
    </a>
  );
}

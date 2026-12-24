// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useId, useState, type ReactNode } from "react";

/** The main action of a view, one that destroys something, or one within a row or a text. */
export type Look = "plain" | "primary" | "danger" | "quiet";

interface ButtonProps {
  readonly children: ReactNode;
  readonly onClick?: () => void;
  readonly type?: "button" | "submit";
  readonly look?: Look;
  /** The accessible name where the text alone says too little, starting with the text. */
  readonly label?: string;
  /** Why the button does nothing now. It keeps its place in the tab order, to tell so. */
  readonly refusal?: string | undefined;
  /** Whether its action runs, during which it does nothing. */
  readonly busy?: boolean;
}

/** A button, which can be off with a reason that is shown on focus and under the pointer. */
export function Button({
  children,
  onClick,
  type = "button",
  look = "plain",
  label,
  refusal,
  busy = false,
}: ButtonProps) {
  const reason = useId();
  const [dismissed, setDismissed] = useState(false);
  const off = refusal !== undefined || busy;
  const button = (
    <button
      type={type}
      className={`button ${look}`}
      aria-label={label}
      aria-disabled={off || undefined}
      aria-busy={busy || undefined}
      aria-describedby={refusal === undefined ? undefined : reason}
      onClick={(event) => {
        if (off) {
          event.preventDefault();
          return;
        }
        onClick?.();
      }}
    >
      {children}
    </button>
  );
  if (refusal === undefined) {
    return button;
  }
  const show = () => {
    setDismissed(false);
  };
  return (
    <span
      className="refused"
      data-dismissed={dismissed || undefined}
      onFocus={show}
      onPointerEnter={show}
      onKeyDown={(event) => {
        if (event.key === "Escape" && !dismissed) {
          event.preventDefault();
          event.stopPropagation();
          setDismissed(true);
        }
      }}
    >
      {button}
      <span id={reason} className="reason">
        {refusal}
      </span>
    </span>
  );
}

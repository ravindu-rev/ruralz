// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useId, useLayoutEffect, useRef, type ReactNode } from "react";

interface DialogProps {
  readonly title: string;
  readonly children: ReactNode;
  /** Called when the user closes the dialog, with the Escape key too. */
  readonly onClose: () => void;
  /** Whether the dialog stays until something it runs is done. */
  readonly busy?: boolean;
  readonly wide?: boolean;
}

/**
 * A modal dialog, open while it is rendered. The browser keeps the focus in it, on its first
 * control at first, and gives the focus back when it closes.
 */
export function Dialog({ title, children, onClose, busy = false, wide = false }: DialogProps) {
  const ref = useRef<HTMLDialogElement>(null);
  const heading = useId();
  useLayoutEffect(() => {
    const dialog = ref.current;
    dialog?.showModal();
    return () => {
      dialog?.close();
    };
  }, []);
  return (
    <dialog
      ref={ref}
      className={wide ? "dialog wide" : "dialog"}
      aria-labelledby={heading}
      closedby={busy ? "none" : "closerequest"}
      onCancel={(event) => {
        event.preventDefault();
        if (!busy) {
          onClose();
        }
      }}
      onClose={(event) => {
        // A browser may close it without asking first, as on a second Escape.
        if (!event.currentTarget.open) {
          onClose();
        }
      }}
    >
      <h2 id={heading}>{title}</h2>
      {children}
    </dialog>
  );
}

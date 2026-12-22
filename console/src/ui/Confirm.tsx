// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState, type ReactNode } from "react";
import { Button } from "./Button";
import { Dialog } from "./Dialog";
import { Failure } from "./Failure";
import { Form, TextField } from "./Form";

interface ConfirmProps {
  readonly title: string;
  /** What the action does and what it means for those it affects. */
  readonly children: ReactNode;
  /** The text of the button that does it. */
  readonly action: string;
  /** What the user types first, the name of what an action that cannot be undone acts on. */
  readonly phrase?: string;
  readonly danger?: boolean;
  readonly busy: boolean;
  readonly error: Error | undefined;
  readonly onConfirm: () => void;
  readonly onClose: () => void;
}

/** Asks before an action, by its name when it cannot be undone. */
export function Confirm({
  title,
  children,
  action,
  phrase,
  danger = false,
  busy,
  error,
  onConfirm,
  onClose,
}: ConfirmProps) {
  const [typed, setTyped] = useState("");
  const errors =
    phrase === undefined || typed.trim() === phrase ? {} : { phrase: `Type ${phrase} exactly.` };
  return (
    <Dialog title={title} busy={busy} onClose={onClose}>
      <Form errors={errors} onSubmit={onConfirm}>
        {children}
        {phrase !== undefined && (
          <TextField
            name="phrase"
            label={`Type ${phrase} to confirm`}
            value={typed}
            onChange={setTyped}
            code
          />
        )}
        {error !== undefined && <Failure error={error} />}
        <div className="buttons">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" look={danger ? "danger" : "primary"} busy={busy}>
            {action}
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}

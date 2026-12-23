// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState, type ReactNode } from "react";
import { Confirm } from "../ui/Confirm";
import { TextAreaField } from "../ui/Form";

interface ReasonedProps {
  readonly title: string;
  /** What is turned down or held back and what comes of it. */
  readonly children: ReactNode;
  /** The text of the button that does it. */
  readonly action: string;
  /** Who reads the reason. */
  readonly hint: string;
  readonly busy: boolean;
  readonly error: Error | undefined;
  /** Called with why, undefined when the user gives no reason. */
  readonly onConfirm: (reason: string | undefined) => void;
  readonly onClose: () => void;
}

/** Asks before something is turned down or held back, and for the reason that goes with it. */
export function Reasoned({ children, hint, onConfirm, ...props }: ReasonedProps) {
  const [reason, setReason] = useState("");
  return (
    <Confirm
      {...props}
      danger
      onConfirm={() => {
        onConfirm(reason.trim() === "" ? undefined : reason.trim());
      }}
    >
      {children}
      <TextAreaField
        name="reason"
        label="Reason, optional"
        hint={hint}
        value={reason}
        onChange={setReason}
      />
    </Confirm>
  );
}

/** Asks before a change is turned down, and for the reason that its author gets. */
export function Reject(props: Omit<ReasonedProps, "action" | "hint">) {
  return (
    <Reasoned {...props} action="Reject" hint="It stays with the change and in the audit log." />
  );
}

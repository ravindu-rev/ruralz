// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState, type ReactNode } from "react";
import { Confirm } from "../ui/Confirm";
import { TextAreaField } from "../ui/Form";

interface RejectProps {
  readonly title: string;
  /** What is turned down and what comes of it. */
  readonly children: ReactNode;
  readonly busy: boolean;
  readonly error: Error | undefined;
  /** Called with why, undefined when the user gives no reason. */
  readonly onReject: (reason: string | undefined) => void;
  readonly onClose: () => void;
}

/** Asks before a change is turned down, and for the reason that its author and the audit log get. */
export function Reject({ title, children, busy, error, onReject, onClose }: RejectProps) {
  const [reason, setReason] = useState("");
  return (
    <Confirm
      title={title}
      action="Reject"
      danger
      busy={busy}
      error={error}
      onConfirm={() => {
        onReject(reason.trim() === "" ? undefined : reason.trim());
      }}
      onClose={onClose}
    >
      {children}
      <TextAreaField
        name="reason"
        label="Reason, optional"
        hint="It stays with the change and in the audit log."
        value={reason}
        onChange={setReason}
      />
    </Confirm>
  );
}

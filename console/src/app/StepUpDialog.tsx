// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import { limits } from "../api/schema.gen";
import { Button } from "../ui/Button";
import { Dialog } from "../ui/Dialog";
import { Form, TextField } from "../ui/Form";
import { useServices } from "./context";
import type { Question } from "./stepup";
import { useStore } from "./store";

/** Returns a TOTP code without the spaces an app shows or pastes in it. */
export function codeOf(typed: string): string {
  return typed.replaceAll(/\s/g, "");
}

/** Returns what is wrong with a TOTP code, or undefined. */
export function codeError(typed: string): string | undefined {
  return new RegExp(limits.SessionRequest.totp.pattern).test(codeOf(typed))
    ? undefined
    : "The code has 6 digits.";
}

/** Asks for the TOTP code of an operation that needs one. */
export function StepUpDialog() {
  const question = useStore(useServices().stepUp);
  return question === undefined ? null : <CodeDialog question={question} />;
}

function CodeDialog({ question }: { question: Question }) {
  const { stepUp } = useServices();
  const [code, setCode] = useState("");
  const { label, refused, busy } = question;
  return (
    <Dialog title="Confirm with a code" busy={busy} onClose={stepUp.cancel}>
      <Form
        errors={{ code: codeError(code) }}
        onSubmit={() => {
          stepUp.submit(codeOf(code));
          setCode("");
        }}
      >
        <p>{label}: this needs a new code from your authenticator app.</p>
        {refused && !busy && (
          <p className="notice bad" role="alert">
            Ruralz Control refused that code. Wait for the next one.
          </p>
        )}
        <TextField
          name="code"
          label="Code"
          hint="Each code works once, the one you signed in with included."
          value={code}
          onChange={setCode}
          inputMode="numeric"
          autoComplete="one-time-code"
          code
        />
        <div className="buttons">
          <Button onClick={stepUp.cancel}>Cancel</Button>
          <Button type="submit" look="primary" busy={busy}>
            Confirm
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}

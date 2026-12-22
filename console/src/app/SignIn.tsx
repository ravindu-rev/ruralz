// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState, type ReactNode } from "react";
import { ProblemError, asError } from "../api/errors";
import { Button } from "../ui/Button";
import { Failure } from "../ui/Failure";
import { Form, TextField } from "../ui/Form";
import { Link } from "../ui/Link";
import { Page } from "../ui/Page";
import { idleLimit } from "./activity";
import { useServices } from "./context";
import type { SignedOut } from "./session";
import { codeError, codeOf } from "./StepUpDialog";

/** What the user is told about the session before. */
const reasons: Readonly<Record<SignedOut, string>> = {
  "signed-out": "You are signed out.",
  ended: "Your session ended or was revoked. Sign in to go on where you were.",
  idle: `You were signed out after ${idleLimit / 60_000} minutes without input. Sign in to go on where you were.`,
};

/** A page before signing in: one narrow column under the Console's name. */
export function Entry({ title, children }: { title: string; children: ReactNode }) {
  return (
    <main className="entry">
      <p className="brand">Ruralz Console</p>
      <Page title={title}>{children}</Page>
    </main>
  );
}

/** Signs a user in with their password and a TOTP code, at whatever address was asked for. */
export function SignIn({ reason }: { reason: SignedOut | undefined }) {
  const { session } = useServices();
  const [user, setUser] = useState("");
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<Error>();
  const signIn = async (): Promise<void> => {
    setBusy(true);
    setError(undefined);
    try {
      await session.signIn({ user: user.trim(), password, totp: codeOf(code) });
    } catch (thrown) {
      // The code is spent, whatever was wrong.
      setCode("");
      setError(asError(thrown));
      setBusy(false);
    }
  };
  return (
    <Entry title="Sign in">
      {reason !== undefined && error === undefined && (
        <p className="notice info" role="status">
          {reasons[reason]}
        </p>
      )}
      {error !== undefined && (
        <Failure
          error={error}
          title={
            error instanceof ProblemError && error.status === 401
              ? "The user, the password or the code is wrong, or the code was used before"
              : "Signing in failed"
          }
        >
          {error instanceof ProblemError && error.status === 401 && (
            <p>Ten failures within 10 minutes lock an account or an address for 10 minutes.</p>
          )}
        </Failure>
      )}
      <Form
        errors={{
          user: user.trim() === "" ? "Enter your user name." : undefined,
          password: password === "" ? "Enter your password." : undefined,
          code: codeError(code),
        }}
        onSubmit={() => {
          if (!busy) {
            void signIn();
          }
        }}
      >
        <TextField
          name="user"
          label="User"
          value={user}
          onChange={setUser}
          autoComplete="username"
        />
        <TextField
          name="password"
          label="Password"
          type="password"
          value={password}
          onChange={setPassword}
          autoComplete="current-password"
        />
        <TextField
          name="code"
          label="Code"
          hint="The 6 digits your authenticator app shows now."
          value={code}
          onChange={setCode}
          inputMode="numeric"
          autoComplete="one-time-code"
          code
        />
        <div className="buttons">
          <Button type="submit" look="primary" busy={busy}>
            Sign in
          </Button>
        </div>
      </Form>
      <p>
        New here? <Link to="/enroll">Enroll with the token an admin gave you</Link>.
      </p>
    </Entry>
  );
}

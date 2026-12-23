// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useState } from "react";
import { limits, type Enrolled } from "../api/schema.gen";
import { Button } from "../ui/Button";
import { Failure } from "../ui/Failure";
import { CheckField, Form, TextField } from "../ui/Form";
import { Link } from "../ui/Link";
import { QRCode } from "../ui/QRCode";
import { Secret } from "../ui/Secret";
import { useAction } from "./action";
import { useServices } from "./context";
import { Entry } from "./SignIn";

/** The shortest and the longest password, in characters. */
const { minLength, maxLength } = limits.EnrollRequest.password;

/** Redeems an account's enrollment token and shows its TOTP enrollment, once. */
export function Enroll() {
  const [enrolled, setEnrolled] = useState<Enrolled>();
  return enrolled === undefined ? (
    <Redeem onEnrolled={setEnrolled} />
  ) : (
    <Authenticator enrolled={enrolled} />
  );
}

/** Asks for the token and the password the user chooses. */
function Redeem({ onEnrolled }: { onEnrolled: (enrolled: Enrolled) => void }) {
  const [token, setToken] = useState("");
  const [password, setPassword] = useState("");
  const [again, setAgain] = useState("");
  const enroll = useAction("access.enroll", onEnrolled);
  const length = Array.from(password).length;
  return (
    <Entry title="Enroll your account">
      <p>
        An admin created your account and gave you an enrollment token, which works once, within an
        hour. You choose your password here, and nobody else learns it.
      </p>
      {enroll.error !== undefined && <Failure error={enroll.error} title="Enrolling failed" />}
      <Form
        errors={{
          token: token.trim() === "" ? "Paste your enrollment token." : undefined,
          password:
            length < minLength || length > maxLength
              ? `The password has ${minLength} to ${maxLength} characters.`
              : undefined,
          again: again === password ? undefined : "The passwords differ.",
        }}
        onSubmit={() => {
          enroll.run({ body: { token: token.trim(), password } }, "Enroll your account");
        }}
      >
        <TextField name="token" label="Enrollment token" value={token} onChange={setToken} code />
        <TextField
          name="password"
          label="Password"
          hint={`${minLength} to ${maxLength} characters. A few unrelated words do well.`}
          type="password"
          value={password}
          onChange={setPassword}
          autoComplete="new-password"
        />
        <TextField
          name="again"
          label="Password again"
          type="password"
          value={again}
          onChange={setAgain}
          autoComplete="new-password"
        />
        <div className="buttons">
          <Button type="submit" look="primary" busy={enroll.busy}>
            Enroll
          </Button>
        </div>
      </Form>
      <p>
        Enrolled already? <Link to="/">Sign in</Link>.
      </p>
    </Entry>
  );
}

/** Returns the key a user types into an authenticator app, in groups of four characters. */
export function manualKey(uri: string): string {
  const secret = new URL(uri).searchParams.get("secret") ?? "";
  return secret.replaceAll(/(.{4})(?=.)/g, "$1 ");
}

/** Shows the TOTP enrollment until the user says that their app has it. */
function Authenticator({ enrolled }: { enrolled: Enrolled }) {
  const { router } = useServices();
  const [saved, setSaved] = useState(false);
  useEffect(() => {
    if (saved) {
      return undefined;
    }
    const ask = (event: BeforeUnloadEvent) => {
      event.preventDefault();
    };
    window.addEventListener("beforeunload", ask);
    return () => {
      window.removeEventListener("beforeunload", ask);
    };
  }, [saved]);
  return (
    <Entry title="Set up your authenticator app">
      <p>
        <strong>{enrolled.user}</strong> is enrolled. Signing in and confirming actions take a code
        from an authenticator app. Add the account to yours now: this is shown only once, and an
        admin has to create a new account when it is lost.
      </p>
      <QRCode text={enrolled.totpUri} label="QR code of the TOTP enrollment" />
      <Secret label="Key to type in" value={manualKey(enrolled.totpUri)} />
      <Secret label="Enrollment URI" value={enrolled.totpUri} />
      <CheckField
        label="My authenticator app shows codes for this account."
        checked={saved}
        onChange={setSaved}
      />
      <div className="buttons">
        <Button
          look="primary"
          refusal={saved ? undefined : "Add the account to your authenticator app first."}
          onClick={() => {
            router.navigate("/", { replace: true });
          }}
        >
          Go to sign in
        </Button>
      </div>
    </Entry>
  );
}

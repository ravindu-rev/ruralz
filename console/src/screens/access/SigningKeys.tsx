// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import { limits, type Access, type SigningKey } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { useRefusal, useServices } from "../../app/context";
import { useAPI } from "../../app/resource";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { CopyButton } from "../../ui/Copy";
import { numberText } from "../../ui/count";
import { Dialog } from "../../ui/Dialog";
import { Failure } from "../../ui/Failure";
import { Form, TextAreaField, TextField } from "../../ui/Form";
import { Loaded } from "../../ui/Loaded";
import { Search, matches } from "../../ui/Search";
import { Table, useMore } from "../../ui/Table";
import { Time } from "../../ui/Time";

/** How each kind of key is called. */
const kinds: Readonly<Record<SigningKey["kind"], string>> = { ssh: "SSH", openpgp: "OpenPGP" };

/** The keys that users sign their commits with, with registering and removing them. */
export function SigningKeys() {
  const live = useAPI("access.get", {});
  const refusal = useRefusal("access.signing-keys.create");
  const [registering, setRegistering] = useState(false);
  return (
    <>
      <div className="toolbar">
        <Button
          look="primary"
          refusal={refusal}
          onClick={() => {
            setRegistering(true);
          }}
        >
          Register a signing key
        </Button>
      </div>
      <p>
        A commit that one of these keys signed counts as its user&apos;s, whatever name and email
        address it carries. The authors of any other commit are not verified, and then a Revision
        that needs an approval needs two.
      </p>
      <Loaded what="the signing keys" live={live}>
        {(access) => (
          <>
            <KeyTable keys={access.signingKeys} onChanged={live.settle} />
            {registering && (
              <Register
                access={access}
                onRegistered={live.settle}
                onClose={() => {
                  setRegistering(false);
                }}
              />
            )}
          </>
        )}
      </Loaded>
    </>
  );
}

interface KeyTableProps {
  readonly keys: readonly SigningKey[];
  readonly onChanged: () => void;
}

function KeyTable({ keys, onChanged }: KeyTableProps) {
  const refusal = useRefusal("access.signing-keys.delete");
  const [filter, setFilter] = useState("");
  const [removing, setRemoving] = useState<SigningKey>();
  const found = keys
    .filter(({ user, kind, fingerprint }) => matches(filter, user, kinds[kind], fingerprint))
    .toSorted(
      (a, b) => a.user.localeCompare(b.user, "en") || Date.parse(a.created) - Date.parse(b.created),
    );
  const { shown, more } = useMore(found);
  return (
    <>
      <Search label="Filter by user, kind or fingerprint" value={filter} onChange={setFilter} />
      <Table
        caption="Commit signing keys"
        rows={shown}
        rowKey={({ id }) => id}
        empty={keys.length === 0 ? "No signing key is registered." : "No signing key matches."}
        room={68}
        columns={[
          { name: "User", cell: ({ user }) => user },
          { name: "Kind", cell: ({ kind }) => kinds[kind] },
          {
            name: "Fingerprint",
            names: true,
            cell: ({ fingerprint }) => (
              <span className="digest">
                <code>{fingerprint}</code>
                <CopyButton text={fingerprint} what={`the fingerprint ${fingerprint}`} />
              </span>
            ),
          },
          { name: "Registered", cell: ({ created }) => <Time value={created} /> },
        ]}
        actions={(key) => (
          <Button
            look="quiet"
            label={`Remove ${key.fingerprint} of ${key.user}`}
            refusal={refusal}
            onClick={() => {
              setRemoving(key);
            }}
          >
            Remove
          </Button>
        )}
      />
      {more}
      {removing !== undefined && (
        <Remove
          signingKey={removing}
          onRemoved={onChanged}
          onClose={() => {
            setRemoving(undefined);
          }}
        />
      )}
    </>
  );
}

interface RemoveProps {
  readonly signingKey: SigningKey;
  readonly onRemoved: () => void;
  readonly onClose: () => void;
}

function Remove({ signingKey: { id, user, fingerprint }, onRemoved, onClose }: RemoveProps) {
  const { notices } = useServices();
  const remove = useAction("access.signing-keys.delete", () => {
    notices.done(`Removed signing key ${fingerprint} of ${user}.`);
    onClose();
    onRemoved();
  });
  return (
    <Confirm
      title={`Remove a signing key of ${user}`}
      action="Remove key"
      danger
      busy={remove.busy}
      error={remove.error}
      onConfirm={() => {
        remove.run({ path: { name: user, id } }, `Remove a signing key of ${user}`);
      }}
      onClose={onClose}
    >
      <p>
        A commit that <code>{fingerprint}</code> signed has authors who are not verified in every
        Revision that is built from now on. The Revisions there are keep their authors. Registering
        the key again gives {user} its commits back.
      </p>
    </Confirm>
  );
}

interface RegisterProps {
  readonly access: Access;
  readonly onRegistered: () => void;
  readonly onClose: () => void;
}

/** The longest text of one key, in characters. */
const { maxLength: longest } = limits.SigningKeyRequest.publicKey;

/** Returns what is wrong with the text of a public key as far as the page can tell. */
function keyError(text: string): string | undefined {
  if (text === "") {
    return "Paste a public key.";
  }
  if (text.includes("PRIVATE KEY")) {
    return "This is a private key, which stays with its owner. Nothing was sent: paste the public key.";
  }
  return text.length > longest ? `At most ${numberText(longest)} characters.` : undefined;
}

function Register({ access, onRegistered, onClose }: RegisterProps) {
  const { notices } = useServices();
  const [name, setName] = useState("");
  const [text, setText] = useState("");
  const user = name.trim();
  const publicKey = text.trim();
  const register = useAction("access.signing-keys.create", ({ fingerprint }) => {
    notices.done(`Registered signing key ${fingerprint} of ${user}.`);
    onClose();
    onRegistered();
  });
  return (
    <Dialog title="Register a signing key" busy={register.busy} onClose={onClose} wide>
      <Form
        errors={{
          user: access.users.some((one) => one.name === user)
            ? undefined
            : "Choose a user who has an account.",
          key: keyError(publicKey),
        }}
        onSubmit={() => {
          register.run(
            { path: { name: user }, body: { publicKey } },
            `Register a signing key of ${user}`,
          );
        }}
      >
        <TextField
          name="user"
          label="User"
          hint="Commits that the key signed count as this user's, so register only a key that they gave you themselves."
          value={name}
          onChange={setName}
          suggestions={access.users.map((one) => one.name)}
          code
        />
        <TextAreaField
          name="key"
          label="Public key"
          hint={
            <>
              The line of an SSH key, as in <code>~/.ssh/id_ed25519.pub</code>, or the block that{" "}
              <code>gpg --armor --export</code> prints.
            </>
          }
          value={text}
          onChange={setText}
          rows={8}
          code
        />
        {register.error !== undefined && <Failure error={register.error} />}
        <div className="buttons">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" look="primary" busy={register.busy}>
            Register key
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}

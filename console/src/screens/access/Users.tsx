// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import { limits, type Access, type Grant, type UserCreated } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { usePrincipal, useRefusal, useServices } from "../../app/context";
import { grantText } from "../../app/permissions";
import { useAPI } from "../../app/resource";
import { hrefOf } from "../../app/router";
import { Badge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { Dialog } from "../../ui/Dialog";
import { Failure } from "../../ui/Failure";
import { Form, TextField, type FieldErrors } from "../../ui/Form";
import { Loaded } from "../../ui/Loaded";
import { Search, matches } from "../../ui/Search";
import { Secret } from "../../ui/Secret";
import { Table, useMore } from "../../ui/Table";
import { Time } from "../../ui/Time";
import { GrantFields, Grants, grantErrors, grantOf, newGrant, type GrantDraft } from "./grants";

type User = Access["users"][number];

/** The user accounts, with creating and deleting them. */
export function Users() {
  const live = useAPI("access.get", {});
  const refusal = useRefusal("access.users.create");
  const [creating, setCreating] = useState(false);
  const [created, setCreated] = useState<UserCreated>();
  return (
    <>
      <div className="toolbar">
        <Button
          look="primary"
          refusal={refusal}
          onClick={() => {
            setCreating(true);
          }}
        >
          Create user
        </Button>
      </div>
      <Loaded what="the users" live={live}>
        {(access) => <UserTable access={access} onChanged={live.settle} />}
      </Loaded>
      {creating && (
        <CreateUser
          onCreated={(user) => {
            setCreating(false);
            setCreated(user);
            live.settle();
          }}
          onClose={() => {
            setCreating(false);
          }}
        />
      )}
      {created !== undefined && (
        <EnrollmentToken
          created={created}
          onClose={() => {
            setCreated(undefined);
          }}
        />
      )}
    </>
  );
}

function UserTable({ access, onChanged }: { access: Access; onChanged: () => void }) {
  const principal = usePrincipal();
  const refusal = useRefusal("access.users.delete");
  const [filter, setFilter] = useState("");
  const [deleting, setDeleting] = useState<string>();
  const grants = new Map<string, Grant[]>();
  for (const binding of access.bindings) {
    grants.set(binding.user, [...(grants.get(binding.user) ?? []), binding]);
  }
  const grantsOf = ({ name }: User) => grants.get(name) ?? [];
  const found = access.users.filter((user) =>
    matches(filter, user.name, ...grantsOf(user).map(grantText)),
  );
  const { shown, more } = useMore(found);
  return (
    <>
      <Search label="Filter by name or role" value={filter} onChange={setFilter} />
      <Table
        caption="Users"
        rows={shown}
        rowKey={({ name }) => name}
        empty="No user matches."
        columns={[
          { name: "User", names: true, cell: ({ name }) => name },
          {
            name: "Account",
            cell: ({ enrolled }) =>
              enrolled ? (
                <Badge tone="ok">Enrolled</Badge>
              ) : (
                <Badge tone="warn">Not enrolled</Badge>
              ),
          },
          { name: "Roles", cell: (user) => <Grants grants={grantsOf(user)} /> },
          {
            name: "API tokens",
            numeric: true,
            cell: ({ name }) => access.tokens.filter((token) => token.user === name).length,
          },
          {
            name: "Signing keys",
            numeric: true,
            cell: ({ name }) => access.signingKeys.filter((key) => key.user === name).length,
          },
          { name: "Created", cell: ({ created }) => <Time value={created} /> },
        ]}
        actions={({ name }) => (
          <Button
            look="quiet"
            label={`Delete ${name}`}
            refusal={
              refusal ??
              (name === principal.user
                ? "Nobody deletes their own account: another admin can."
                : undefined)
            }
            onClick={() => {
              setDeleting(name);
            }}
          >
            Delete
          </Button>
        )}
      />
      {more}
      {deleting !== undefined && (
        <DeleteUser
          name={deleting}
          onDeleted={onChanged}
          onClose={() => {
            setDeleting(undefined);
          }}
        />
      )}
    </>
  );
}

interface DeleteUserProps {
  readonly name: string;
  readonly onDeleted: () => void;
  readonly onClose: () => void;
}

function DeleteUser({ name, onDeleted, onClose }: DeleteUserProps) {
  const { notices } = useServices();
  const remove = useAction("access.users.delete", () => {
    notices.done(`Deleted user ${name}.`);
    onClose();
    onDeleted();
  });
  return (
    <Confirm
      title={`Delete user ${name}`}
      action="Delete user"
      phrase={name}
      danger
      busy={remove.busy}
      error={remove.error}
      onConfirm={() => {
        remove.run({ path: { name } }, `Delete user ${name}`);
      }}
      onClose={onClose}
    >
      <p>
        This signs {name} out and deletes the account with its role bindings, API tokens and commit
        signing keys. It cannot be undone: a new account of the same name enrolls again.
      </p>
    </Confirm>
  );
}

/** A line of the form with an identity that stays when another line is removed. */
interface GrantLine {
  readonly id: number;
  readonly draft: GrantDraft;
}

interface CreateUserProps {
  readonly onCreated: (created: UserCreated) => void;
  readonly onClose: () => void;
}

function CreateUser({ onCreated, onClose }: CreateUserProps) {
  const [name, setName] = useState("");
  const [lines, setLines] = useState<readonly GrantLine[]>([{ id: 0, draft: newGrant }]);
  const create = useAction("access.users.create", onCreated);
  const user = name.trim();
  const errors: FieldErrors = Object.assign(
    { user: userNameError(user) },
    ...lines.map(({ id, draft }) => grantErrors(draft, `${id}-`)),
  ) as FieldErrors;
  return (
    <Dialog title="Create user" busy={create.busy} onClose={onClose} wide>
      <Form
        errors={errors}
        onSubmit={() => {
          create.run(
            { body: { name: user, grants: lines.map(({ draft }) => grantOf(draft)) } },
            `Create user ${user}`,
          );
        }}
      >
        <TextField name="user" label="User name" value={name} onChange={setName} code />
        {lines.map(({ id, draft }, index) => (
          <fieldset key={id}>
            <legend>Role {index + 1}</legend>
            <GrantFields
              draft={draft}
              prefix={`${id}-`}
              onChange={(changed) => {
                setLines(lines.map((line) => (line.id === id ? { id, draft: changed } : line)));
              }}
            >
              <div className="buttons">
                <Button
                  label={`Remove role ${index + 1}`}
                  onClick={() => {
                    setLines(lines.filter((line) => line.id !== id));
                  }}
                >
                  Remove
                </Button>
              </div>
            </GrantFields>
          </fieldset>
        ))}
        <div>
          <Button
            onClick={() => {
              const last = lines.at(-1)?.id ?? 0;
              setLines([...lines, { id: last + 1, draft: newGrant }]);
            }}
          >
            Add a role
          </Button>
        </div>
        {create.error !== undefined && <Failure error={create.error} />}
        <div className="buttons">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" look="primary" busy={create.busy}>
            Create user
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}

/** Returns what is wrong with a new user's name, or undefined. */
function userNameError(name: string): string | undefined {
  return new RegExp(limits.UserRequest.name.pattern).test(name)
    ? undefined
    : "1 to 64 of a-z, 0-9, dot, underscore and hyphen, starting with a letter or a digit.";
}

/** Shows a new account's enrollment token, once. */
function EnrollmentToken({ created, onClose }: { created: UserCreated; onClose: () => void }) {
  return (
    <Dialog title={`User ${created.name} is created`} onClose={onClose} wide>
      <p>
        Give {created.name} this enrollment token in a way that only they read. It works once, until{" "}
        <Time value={created.expires} />, and is shown only now.
      </p>
      <Secret label="Enrollment token" value={created.enrollToken} />
      <p>They redeem it at this address, where they choose their password:</p>
      <Secret label="Address" value={`${window.location.origin}${hrefOf("/enroll")}`} />
      <div className="buttons">
        <Button look="primary" onClick={onClose}>
          Done
        </Button>
      </div>
    </Dialog>
  );
}

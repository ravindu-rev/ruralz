// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { Access, Binding } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { usePrincipal, useRefusal, useServices } from "../../app/context";
import { grantText, scopeText } from "../../app/permissions";
import { useAPI } from "../../app/resource";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { Dialog } from "../../ui/Dialog";
import { Failure } from "../../ui/Failure";
import { Form, TextField } from "../../ui/Form";
import { Loaded } from "../../ui/Loaded";
import { Search, matches } from "../../ui/Search";
import { Table, useMore } from "../../ui/Table";
import { GrantFields, grantErrors, grantOf, newGrant } from "./grants";

/** The role bindings, with adding and deleting them. */
export function Bindings() {
  const live = useAPI("access.get", {});
  const refusal = useRefusal("access.bindings.create");
  const [creating, setCreating] = useState(false);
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
          Bind a role
        </Button>
      </div>
      <Loaded what="the role bindings" live={live}>
        {(access) => (
          <>
            <BindingTable access={access} onChanged={live.settle} />
            {creating && (
              <CreateBinding
                users={access.users.map(({ name }) => name)}
                onCreated={live.settle}
                onClose={() => {
                  setCreating(false);
                }}
              />
            )}
          </>
        )}
      </Loaded>
    </>
  );
}

function BindingTable({ access, onChanged }: { access: Access; onChanged: () => void }) {
  const principal = usePrincipal();
  const refusal = useRefusal("access.bindings.delete");
  const [filter, setFilter] = useState("");
  const [deleting, setDeleting] = useState<Binding>();
  const found = access.bindings.filter((binding) =>
    matches(filter, binding.user, binding.role, scopeText(binding.scope)),
  );
  const { shown, more } = useMore(found);
  return (
    <>
      <Search label="Filter by user, role or scope" value={filter} onChange={setFilter} />
      <Table
        caption="Role bindings"
        rows={shown}
        rowKey={({ id }) => id}
        empty={access.bindings.length === 0 ? "No user has a role." : "No role binding matches."}
        columns={[
          { name: "User", names: true, cell: ({ user }) => user },
          { name: "Role", cell: ({ role }) => role },
          { name: "Scope", cell: ({ scope }) => scopeText(scope) },
        ]}
        actions={(binding) => (
          <Button
            look="quiet"
            label={`Delete ${grantText(binding)} of ${binding.user}`}
            refusal={
              refusal ??
              (binding.user === principal.user
                ? "Nobody edits their own bindings: another admin can."
                : undefined)
            }
            onClick={() => {
              setDeleting(binding);
            }}
          >
            Delete
          </Button>
        )}
      />
      {more}
      {deleting !== undefined && (
        <DeleteBinding
          binding={deleting}
          onDeleted={onChanged}
          onClose={() => {
            setDeleting(undefined);
          }}
        />
      )}
    </>
  );
}

interface DeleteBindingProps {
  readonly binding: Binding;
  readonly onDeleted: () => void;
  readonly onClose: () => void;
}

function DeleteBinding({ binding, onDeleted, onClose }: DeleteBindingProps) {
  const { notices } = useServices();
  const { id, user } = binding;
  const remove = useAction("access.bindings.delete", () => {
    notices.done(`${user} no longer has the role ${grantText(binding)}.`);
    onClose();
    onDeleted();
  });
  return (
    <Confirm
      title={`Delete a role of ${user}`}
      action="Delete binding"
      danger
      busy={remove.busy}
      error={remove.error}
      onConfirm={() => {
        remove.run({ path: { id } }, `Delete ${grantText(binding)} of ${user}`);
      }}
      onClose={onClose}
    >
      <p>
        {user} loses the role <strong>{grantText(binding)}</strong> at once, in every session and
        API token. Binding it again gives it back.
      </p>
    </Confirm>
  );
}

interface CreateBindingProps {
  readonly users: readonly string[];
  readonly onCreated: () => void;
  readonly onClose: () => void;
}

function CreateBinding({ users, onCreated, onClose }: CreateBindingProps) {
  const principal = usePrincipal();
  const { notices } = useServices();
  const [name, setName] = useState("");
  const [draft, setDraft] = useState(newGrant);
  const user = name.trim();
  const grant = grantOf(draft);
  const create = useAction("access.bindings.create", () => {
    notices.done(`${user} has the role ${grantText(grant)}.`);
    onClose();
    onCreated();
  });
  const userError = () => {
    if (!users.includes(user)) {
      return "Choose a user who has an account.";
    }
    return user === principal.user
      ? "Nobody edits their own bindings: another admin can."
      : undefined;
  };
  return (
    <Dialog title="Bind a role" busy={create.busy} onClose={onClose} wide>
      <Form
        errors={{ user: userError(), ...grantErrors(draft, "") }}
        onSubmit={() => {
          create.run({ body: { user, ...grant } }, `Bind ${grantText(grant)} to ${user}`);
        }}
      >
        <TextField
          name="user"
          label="User"
          value={name}
          onChange={setName}
          suggestions={users.filter((one) => one !== principal.user)}
          code
        />
        <GrantFields draft={draft} prefix="" onChange={setDraft} />
        {create.error !== undefined && <Failure error={create.error} />}
        <div className="buttons">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" look="primary" busy={create.busy}>
            Bind role
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}

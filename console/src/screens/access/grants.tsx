// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import { limits, roleValues, type Grant, type Role, type Scope } from "../../api/schema.gen";
import { grantText } from "../../app/permissions";
import { SelectField, TextField, type FieldErrors } from "../../ui/Form";

/** What a user picks a grant with: a role, a kind of scope and its name. */
export interface GrantDraft {
  readonly role: Role;
  readonly kind: Scope["kind"];
  readonly name: string;
}

/** The grant a new line starts with, the least there is. */
export const newGrant: GrantDraft = { role: "viewer", kind: "global", name: "" };

const kinds: readonly { value: Scope["kind"]; text: string }[] = [
  { value: "global", text: "Global" },
  { value: "environment", text: "One Environment" },
  { value: "cluster", text: "One Cluster" },
];

/** What each role is for, beside its name. */
const purposes: Readonly<Record<Role, string>> = {
  viewer: "reads all but Access, secrets and the audit log",
  operator: "runs Rollouts and Nodes",
  editor: "writes configuration back",
  approver: "approves promotions and reverts",
  "security-admin": "holds trust, Enrollment and revocations",
  admin: "every role but approver",
  auditor: "reads the audit log",
};

/** Returns the grant of a draft. */
export function grantOf({ role, kind, name }: GrantDraft): Grant {
  return { role, scope: kind === "global" ? { kind } : { kind, name: name.trim() } };
}

/** Returns what is wrong with a draft's fields, whose names start with prefix. */
export function grantErrors({ kind, name }: GrantDraft, prefix: string): FieldErrors {
  const length = name.trim().length;
  if (kind === "global" || (length > 0 && length <= limits.Scope.name.maxLength)) {
    return {};
  }
  return { [`${prefix}name`]: `Name the ${kind === "cluster" ? "Cluster" : "Environment"}.` };
}

interface GrantFieldsProps {
  readonly draft: GrantDraft;
  readonly onChange: (draft: GrantDraft) => void;
  /** What the names of the fields start with, for a form with several grants. */
  readonly prefix: string;
  /** What follows the fields in their line. */
  readonly children?: ReactNode;
}

/** The fields of one grant. */
export function GrantFields({ draft, onChange, prefix, children }: GrantFieldsProps) {
  return (
    <>
      <SelectField
        name={`${prefix}role`}
        label="Role"
        value={draft.role}
        onChange={(role) => {
          onChange({ ...draft, role });
        }}
        options={roleValues.map((role) => ({ value: role, text: `${role}: ${purposes[role]}` }))}
      />
      <div className="row">
        <SelectField
          name={`${prefix}kind`}
          label="Scope"
          value={draft.kind}
          onChange={(kind) => {
            onChange({ ...draft, kind });
          }}
          options={kinds}
        />
        {draft.kind !== "global" && (
          <TextField
            name={`${prefix}name`}
            label={draft.kind === "cluster" ? "Cluster" : "Environment"}
            value={draft.name}
            onChange={(name) => {
              onChange({ ...draft, name });
            }}
            code
          />
        )}
        {children}
      </div>
    </>
  );
}

/** Grants in a table's cell, one a line. */
export function Grants({ grants }: { grants: readonly Grant[] }) {
  const texts = [...new Set(grants.map(grantText))];
  return texts.length === 0 ? (
    <span className="none">None</span>
  ) : (
    <ul className="lines">
      {texts.map((text) => (
        <li key={text}>{text}</li>
      ))}
    </ul>
  );
}

/** Reports whether any of a row's words holds what the user filters by. */
export function matches(filter: string, ...words: readonly string[]): boolean {
  const text = filter.trim().toLowerCase();
  return words.some((word) => word.toLowerCase().includes(text));
}

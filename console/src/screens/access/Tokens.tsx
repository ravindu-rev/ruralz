// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import {
  limits,
  operations,
  type Access,
  type Grant,
  type OperationName,
  type Principal,
  type Token,
  type TokenIssued,
} from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { useNow, usePrincipal, useRefusal, useServices } from "../../app/context";
import { grantText, holdsGrant, refusal } from "../../app/permissions";
import { useAPI } from "../../app/resource";
import { Badge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { Dialog } from "../../ui/Dialog";
import { Failure } from "../../ui/Failure";
import { Choices, Form, SelectField, TextField, type Choice } from "../../ui/Form";
import { Loaded } from "../../ui/Loaded";
import { Search, matches } from "../../ui/Search";
import { Secret } from "../../ui/Secret";
import { Table, useMore } from "../../ui/Table";
import { Time } from "../../ui/Time";
import { Grants } from "./grants";

/** The bounds of an API token's lifetime. */
const { days: lifetime, never: endless } = limits.TokenRequest;

/** The API tokens, with issuing and revoking them. */
export function Tokens() {
  const live = useAPI("access.get", {});
  const refused = useRefusal("access.tokens.create");
  const [issuing, setIssuing] = useState(false);
  const [issued, setIssued] = useState<TokenIssued>();
  return (
    <>
      <div className="toolbar">
        <Button
          look="primary"
          refusal={refused}
          onClick={() => {
            setIssuing(true);
          }}
        >
          Issue an API token
        </Button>
      </div>
      <Loaded what="the API tokens" live={live}>
        {(access) => (
          <>
            <TokenTable tokens={access.tokens} onChanged={live.settle} />
            {issuing && (
              <IssueToken
                access={access}
                onIssued={(token) => {
                  setIssuing(false);
                  setIssued(token);
                  live.settle();
                }}
                onClose={() => {
                  setIssuing(false);
                }}
              />
            )}
          </>
        )}
      </Loaded>
      {issued !== undefined && (
        <Issued
          token={issued}
          onClose={() => {
            setIssued(undefined);
          }}
        />
      )}
    </>
  );
}

function TokenTable({ tokens, onChanged }: { tokens: readonly Token[]; onChanged: () => void }) {
  const refused = useRefusal("access.tokens.delete");
  const now = useNow();
  const [filter, setFilter] = useState("");
  const [revoking, setRevoking] = useState<Token>();
  const found = tokens.filter(({ id, user, grants }) =>
    matches(filter, id, user, ...grants.map(grantText)),
  );
  const { shown, more } = useMore(found);
  return (
    <>
      <Search label="Filter by ID, user or role" value={filter} onChange={setFilter} />
      <Table
        caption="API tokens"
        rows={shown}
        rowKey={({ id }) => id}
        empty={tokens.length === 0 ? "No API token is issued." : "No API token matches."}
        room={76}
        columns={[
          { name: "ID", names: true, cell: ({ id }) => <code>{id}</code> },
          { name: "User", cell: ({ user }) => user },
          { name: "Roles", cell: ({ grants }) => <Grants grants={grants} /> },
          {
            name: "Operations",
            cell: ({ operations: only }) =>
              only === undefined ? (
                "All of its roles"
              ) : (
                <ul className="lines">
                  {only.map((name) => (
                    <li key={name}>
                      <code>{name}</code>
                    </li>
                  ))}
                </ul>
              ),
          },
          { name: "Created", cell: ({ created }) => <Time value={created} /> },
          {
            name: "Expires",
            cell: ({ expires }) =>
              expires === undefined ? (
                <Badge tone="warn">Never</Badge>
              ) : (
                <>
                  <Time value={expires} />{" "}
                  {Date.parse(expires) <= now && <Badge tone="neutral">Expired</Badge>}
                </>
              ),
          },
        ]}
        actions={(token) => (
          <Button
            look="quiet"
            label={`Revoke ${token.id}`}
            refusal={refused}
            onClick={() => {
              setRevoking(token);
            }}
          >
            Revoke
          </Button>
        )}
      />
      {more}
      {revoking !== undefined && (
        <RevokeToken
          token={revoking}
          onRevoked={onChanged}
          onClose={() => {
            setRevoking(undefined);
          }}
        />
      )}
    </>
  );
}

interface RevokeTokenProps {
  readonly token: Token;
  readonly onRevoked: () => void;
  readonly onClose: () => void;
}

function RevokeToken({ token, onRevoked, onClose }: RevokeTokenProps) {
  const { notices } = useServices();
  const { id, user } = token;
  const revoke = useAction("access.tokens.delete", () => {
    notices.done(`Revoked API token ${id} of ${user}.`);
    onClose();
    onRevoked();
  });
  return (
    <Confirm
      title="Revoke an API token"
      action="Revoke token"
      phrase={id}
      danger
      busy={revoke.busy}
      error={revoke.error}
      onConfirm={() => {
        revoke.run({ path: { id } }, `Revoke API token ${id} of ${user}`);
      }}
      onClose={onClose}
    >
      <p>
        Whatever uses this token of {user} is refused at once. It cannot be undone: issue a new
        token instead.
      </p>
    </Confirm>
  );
}

/** Returns names as a list in a sentence, such as "a, b and c". */
function listText(names: readonly string[]): string {
  return new Intl.ListFormat("en-GB").format(names);
}

/** Returns the operations that a token's grants allow it to call, by name. */
function operationsOf(user: string, grants: readonly Grant[]): readonly OperationName[] {
  const names = Object.keys(operations) as OperationName[];
  const token: Principal = { kind: "token", user, grants };
  return names
    .filter((name) => operations[name].role !== "" && refusal(token, name) === undefined)
    .sort();
}

interface IssueTokenProps {
  readonly access: Access;
  readonly onIssued: (token: TokenIssued) => void;
  readonly onClose: () => void;
}

function IssueToken({ access, onIssued, onClose }: IssueTokenProps) {
  const principal = usePrincipal();
  const [user, setUser] = useState(principal.user);
  const [left, setLeft] = useState<ReadonlySet<string>>(new Set());
  const [limited, setLimited] = useState(false);
  const [only, setOnly] = useState<ReadonlySet<string>>(new Set());
  const [never, setNever] = useState(false);
  const [days, setDays] = useState(String(lifetime.default));
  const issue = useAction("access.tokens.create", onIssued);

  const held = new Map(
    access.bindings
      .filter((binding) => binding.user === user)
      .map(({ role, scope }) => [grantText({ role, scope }), { role, scope }]),
  );
  const choices: readonly Choice[] = [...held].map(([text, grant]) => ({
    value: text,
    text,
    refusal: holdsGrant(principal, grant)
      ? undefined
      : "A token carries only roles that its issuer holds too, and you do not hold this one.",
  }));
  const chosen = choices.filter((one) => one.refusal === undefined && !left.has(one.value));
  const grants = chosen.flatMap(({ value }) => held.get(value) ?? []);
  const callable = operationsOf(user, grants);
  const allowed = callable.filter((name) => only.has(name));
  const lasts = Number(days);
  const endlessNames: readonly string[] = endless.operations;
  const mayBeEndless = limited && allowed.every((name) => endlessNames.includes(name));
  return (
    <Dialog title="Issue an API token" busy={issue.busy} onClose={onClose} wide>
      <Form
        errors={{
          grants: grants.length === 0 ? "Choose at least one role." : undefined,
          operations:
            limited && allowed.length === 0 ? "Choose at least one operation." : undefined,
          expiry:
            never && !mayBeEndless
              ? `Only a token limited to ${listText(endless.operations)} may never expire.`
              : undefined,
          days:
            never ||
            (Number.isInteger(lasts) && lasts >= lifetime.minimum && lasts <= lifetime.maximum)
              ? undefined
              : `${lifetime.minimum} to ${lifetime.maximum} days.`,
        }}
        onSubmit={() => {
          issue.run(
            {
              body: {
                user,
                grants,
                ...(limited && { operations: allowed }),
                ...(never ? { never } : { days: lasts }),
              },
            },
            `Issue an API token of ${user}`,
          );
        }}
      >
        <SelectField
          name="user"
          label="User"
          hint="The token acts as this user, and the audit log names it so."
          value={user}
          onChange={(name) => {
            setUser(name);
            setLeft(new Set());
          }}
          options={access.users.map(({ name }) => ({ value: name, text: name }))}
        />
        <Choices
          name="grants"
          label="Roles"
          choices={choices}
          empty={`${user} has no role.`}
          chosen={new Set(chosen.map(({ value }) => value))}
          onChange={(values) => {
            setLeft(new Set(choices.map(({ value }) => value).filter((one) => !values.has(one))));
          }}
        />
        <SelectField
          name="limited"
          label="What it may call"
          value={limited ? "some" : "all"}
          onChange={(value) => {
            setLimited(value === "some");
          }}
          options={[
            { value: "all", text: "Every operation of these roles" },
            { value: "some", text: "Only some of their operations" },
          ]}
        />
        {limited && (
          <Choices
            name="operations"
            label="Operations"
            choices={callable.map((name) => ({ value: name, text: name, refusal: undefined }))}
            empty="These roles call no operation."
            chosen={new Set<string>(allowed)}
            onChange={setOnly}
          />
        )}
        <SelectField
          name="expiry"
          label="Expiry"
          hint="A token without an end is for the automation that replaces a Ruralz Control replica."
          value={never ? "never" : "days"}
          onChange={(value) => {
            setNever(value === "never");
          }}
          options={[
            { value: "days", text: "After some days" },
            { value: "never", text: "Never" },
          ]}
        />
        {!never && (
          <TextField name="days" label="Days" value={days} onChange={setDays} inputMode="numeric" />
        )}
        {issue.error !== undefined && <Failure error={issue.error} />}
        <div className="buttons">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" look="primary" busy={issue.busy}>
            Issue token
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}

/** Shows a new API token, once. */
function Issued({ token, onClose }: { token: TokenIssued; onClose: () => void }) {
  return (
    <Dialog title="The API token is issued" onClose={onClose} wide>
      <p>
        Store this token of {token.user} where its user reads it from, such as a secret of the CI
        system. It is shown only now and{" "}
        {token.expires === undefined ? (
          "never expires"
        ) : (
          <>
            expires <Time value={token.expires} />
          </>
        )}
        .
      </p>
      <Secret label="API token" value={token.token} />
      <div className="buttons">
        <Button look="primary" onClick={onClose}>
          Done
        </Button>
      </div>
    </Dialog>
  );
}

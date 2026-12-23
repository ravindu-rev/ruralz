// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import { revocationTypeValues, type Revocation, type RevocationType } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { useNow, usePrincipal } from "../../app/context";
import { ClustersFor } from "../../control/choose";
import { SignedFailure } from "../../control/SignedFailure";
import { Button } from "../../ui/Button";
import { Dialog } from "../../ui/Dialog";
import { Form, SelectField, TextAreaField, TextField } from "../../ui/Form";
import { ExactTime } from "../../ui/Time";
import { nameOf } from "./Entries";
import { errorsOf, itemOf, kinds, momentOf, textError, valuesOf } from "./item";

interface RevokeProps {
  /** The Cluster that the user looks at, empty for none. */
  readonly cluster: string;
  /** An entry of another Cluster that names the credential too. */
  readonly like: Revocation | undefined;
  /** The entries that are shown, whose issuers the form suggests. */
  readonly entries: readonly Revocation[];
  /** Called with what was done. */
  readonly onDone: (text: string) => void;
  readonly onClose: () => void;
}

/** Revokes one credential in one Cluster. */
export function Revoke({ cluster, like, entries, onDone, onClose }: RevokeProps) {
  return (
    <Dialog title="Revoke a credential" wide onClose={onClose}>
      <p>
        The Nodes of a Cluster refuse a credential on its list within seconds, whatever Revision
        they run.
      </p>
      <ClustersFor name="revocations.create">
        {(names) => (
          <Item
            names={names.filter((name) => name !== like?.cluster)}
            asked={cluster}
            like={like}
            entries={entries}
            onDone={onDone}
            onClose={onClose}
          />
        )}
      </ClustersFor>
    </Dialog>
  );
}

interface ItemProps extends Omit<RevokeProps, "cluster"> {
  /** The Clusters to choose from. */
  readonly names: readonly string[];
  readonly asked: string;
}

function Item({ names, asked, like, entries, onDone, onClose }: ItemProps) {
  const { user } = usePrincipal();
  const now = useNow();
  const [cluster, setCluster] = useState(names.includes(asked) ? asked : "");
  const [type, setType] = useState<RevocationType>(like?.item.type ?? "jwt");
  const [values, setValues] = useState(valuesOf(like?.item));
  const [reason, setReason] = useState(like?.reason ?? "");
  const why = reason.trim();
  const create = useAction("revocations.create", (entry) => {
    // The entry that is there already keeps the reason and the name it was added with.
    const held = entry.reason !== why || entry.createdBy.name !== user;
    onDone(
      held
        ? `Cluster ${entry.cluster} refuses ${nameOf(entry.item)} for as long already, by an entry of ${entry.createdBy.name}.`
        : `Cluster ${entry.cluster} refuses ${nameOf(entry.item)}.`,
    );
  });
  const issuers = [
    ...new Set(
      entries.flatMap(({ item }) =>
        "issuer" in item && (item.type === "certificate") === (type === "certificate")
          ? [item.issuer]
          : [],
      ),
    ),
  ].sort();
  return (
    <Form
      errors={{
        cluster: cluster === "" ? "Choose a Cluster." : undefined,
        ...errorsOf(type, values, now),
        reason: textError(reason),
      }}
      onSubmit={() => {
        const item = itemOf(type, values, now);
        create.run(
          { body: { cluster, item, reason: why } },
          `Revoke ${nameOf(item)} in Cluster ${cluster}`,
        );
      }}
    >
      <div className="row">
        <SelectField
          name="cluster"
          label="Cluster"
          hint="Those whose list your roles let you change."
          value={cluster}
          onChange={setCluster}
          options={[
            { value: "", text: "Choose a Cluster" },
            ...names.map((name) => ({ value: name, text: name })),
          ]}
        />
        <SelectField
          name="type"
          label="Type"
          value={type}
          onChange={setType}
          options={revocationTypeValues.map((value) => ({ value, text: kinds[value].name }))}
        />
      </div>
      <p>{kinds[type].means}</p>
      {kinds[type].fields.map(({ name, label, hint, time }) => {
        const at = time === true ? momentOf(values[name]) : undefined;
        return (
          <TextField
            key={name}
            name={name}
            label={label}
            hint={
              at === undefined ? (
                hint
              ) : (
                <>
                  That is <ExactTime value={new Date(at).toISOString()} /> here.
                </>
              )
            }
            value={values[name]}
            onChange={(value) => {
              setValues({ ...values, [name]: value });
            }}
            code
            suggestions={name === "issuer" ? issuers : []}
          />
        );
      })}
      <TextAreaField
        name="reason"
        label="Reason"
        hint="It stays with the entry and in the audit log. Nodes do not get it."
        value={reason}
        onChange={setReason}
        rows={2}
      />
      {create.error !== undefined && <SignedFailure error={create.error} />}
      <div className="buttons">
        <Button onClick={onClose}>Cancel</Button>
        <Button type="submit" look="danger" busy={create.busy}>
          Revoke
        </Button>
      </div>
    </Form>
  );
}

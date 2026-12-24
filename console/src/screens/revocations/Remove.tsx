// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Revocation, RevocationState } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { Confirm } from "../../ui/Confirm";
import { countText } from "../../ui/count";
import { Credential, nameOf, nodesThatSee } from "./Entries";

interface RemoveProps {
  /** The entry of a revoked IdP key. */
  readonly entry: Revocation;
  readonly states: readonly RevocationState[];
  readonly onDone: (text: string) => void;
  readonly onClose: () => void;
}

/** Asks before the entry of an IdP key is removed, after which its tokens are good again. */
export function Remove({ entry, states, onDone, onClose }: RemoveProps) {
  const { id, cluster, item } = entry;
  const nodes = nodesThatSee(states, id);
  const title = `Remove ${nameOf(item)} from the list of Cluster ${cluster}`;
  const remove = useAction("revocations.delete", () => {
    onDone(`The Nodes of Cluster ${cluster} no longer refuse ${nameOf(item)}.`);
  });
  return (
    <Confirm
      title={title}
      action="Remove"
      danger
      busy={remove.busy}
      error={remove.error}
      onConfirm={() => {
        remove.run({ path: { entryId: id } }, title);
      }}
      onClose={onClose}
    >
      <div>
        <Credential item={item} />
      </div>
      <p>
        The Nodes take the key from its issuer again, and with it every token that it signed. Remove
        the entry only when the key is no danger.
      </p>
      {nodes > 0 && (
        <p className="notice bad">
          Its issuer still serves the key to {countText(nodes, "connected Node")}, so whoever holds
          it signs tokens that these Nodes accept as soon as the entry is gone.
        </p>
      )}
    </Confirm>
  );
}

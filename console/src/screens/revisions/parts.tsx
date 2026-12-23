// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Revision } from "../../api/schema.gen";
import { Badge } from "../../ui/Badge";
import { Digest } from "../../ui/Digest";

/** Whether a Cluster uses a Revision, and whether none ever may again. */
export function Use({ revision: { inUse, tombstoned } }: { revision: Revision }) {
  return (
    <>
      {inUse && <Badge tone="info">In use</Badge>}{" "}
      {tombstoned && <Badge tone="bad">Tombstoned</Badge>}
    </>
  );
}

/** The online key that signed a Revision, once one has. */
export function SigningKey({ id }: { id: string | undefined }) {
  return id === undefined ? (
    <span className="none">Not signed yet</span>
  ) : (
    <Digest value={id} what="the signing key's ID" />
  );
}

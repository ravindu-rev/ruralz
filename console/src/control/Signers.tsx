// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Revision } from "../api/schema.gen";
import { Badge } from "../ui/Badge";
import { Identified } from "../ui/Identified";
import { Why } from "./Why";

interface SignersProps {
  readonly revision: Pick<Revision, "signatures">;
  /** The artifact as the Revision names it, its repository and digest. */
  readonly artifact: string;
}

/** Who signed an artifact of a Revision, as the online check found when it was built. */
export function Signers({ revision, artifact }: SignersProps) {
  const { signers = [], unverified } =
    revision.signatures.find((found) => found.artifact === artifact) ?? {};
  if (signers.length > 0) {
    return (
      <ul className="lines">
        {signers.map((signer) => (
          <li key={signer}>
            <Badge tone="ok">Signed</Badge> by <Identified text={signer} />
          </li>
        ))}
      </ul>
    );
  }
  return unverified === undefined ? (
    <span className="none">Not checked</span>
  ) : (
    <>
      <Badge tone="warn">Not verified</Badge> <Why reason={unverified} />
    </>
  );
}

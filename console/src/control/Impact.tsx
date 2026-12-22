// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Impact as Changed } from "../api/schema.gen";
import { Badge } from "../ui/Badge";

/**
 * What a change of the Revision may change for clients. What takes a second look before anyone
 * lets it through stands out: security, a Capability for a Plugin, and what nobody can tell.
 */
export function Impact({ impact }: { impact: Omit<Changed, "unknown"> & Partial<Changed> }) {
  const { impacts, grantsCapability, unknown = false } = impact;
  if (unknown) {
    return (
      <span>
        <Badge tone="warn">Unknown</Badge> as one of the two Revisions fails the checks of this
        release
      </span>
    );
  }
  if (impacts.length === 0 && !grantsCapability) {
    return <span className="none">None</span>;
  }
  const usual = impacts.filter((one) => one !== "security");
  return (
    <span className="badges">
      {impacts.includes("security") && <Badge tone="warn">security</Badge>}{" "}
      {grantsCapability && <Badge tone="warn">grants a Capability</Badge>}{" "}
      {usual.length > 0 && <span>{usual.join(", ")}</span>}
    </span>
  );
}

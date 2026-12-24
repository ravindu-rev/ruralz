// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ComponentType } from "react";
import type { OperationName } from "../../api/schema.gen";
import { usePrincipal } from "../../app/context";
import { refusal } from "../../app/permissions";
import { Page } from "../../ui/Page";
import { ControlHealth } from "./ControlHealth";
import { DriftInBrief } from "./DriftInBrief";
import { Environments } from "./Environments";
import { Fleet } from "./Fleet";

/**
 * One part of Overview, a module of its own that sums up what other screens show in full. A user
 * who may not call the operation it reads does not see it.
 */
interface Summary {
  readonly reads: OperationName;
  readonly Component: ComponentType;
}

/** The parts of Overview in their order. */
const summaries: readonly Summary[] = [
  { reads: "environments.list", Component: Environments },
  { reads: "clusters.list", Component: Fleet },
  { reads: "drift.list", Component: DriftInBrief },
  { reads: "replicas.health", Component: ControlHealth },
];

/** The state of everything the user may see, in one place. */
export function Overview() {
  const principal = usePrincipal();
  const seen = summaries.filter(({ reads }) => refusal(principal, reads) === undefined);
  return (
    <Page title="Overview">
      {seen.map(({ reads, Component }) => (
        <Component key={reads} />
      ))}
      {seen.length === 0 && (
        <p>
          {principal.grants.length === 0
            ? "Your account has no role yet. An admin binds roles under Access."
            : "Your roles show nothing here. The navigation leads to what they allow."}
        </p>
      )}
    </Page>
  );
}

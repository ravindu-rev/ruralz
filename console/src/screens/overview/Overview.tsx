// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ComponentType } from "react";
import type { OperationName } from "../../api/schema.gen";
import { usePrincipal } from "../../app/context";
import { refusal } from "../../app/permissions";
import { Page, Section } from "../../ui/Page";
import { ControlHealth } from "./ControlHealth";

/**
 * One part of Overview, a module of its own that sums up what another screen shows in full. A
 * user who may not call the operation it reads does not see it.
 */
export interface Summary {
  readonly title: string;
  readonly reads: OperationName;
  readonly Component: ComponentType;
}

/**
 * The parts of Overview in their order. The Environments, Clusters, Rollouts and Drift each add
 * theirs here, above the replicas' health.
 */
const summaries: readonly Summary[] = [
  { title: "Ruralz Control", reads: "replicas.health", Component: ControlHealth },
];

/** The state of everything the user may see, in one place. */
export function Overview() {
  const principal = usePrincipal();
  const seen = summaries.filter(({ reads }) => refusal(principal, reads) === undefined);
  return (
    <Page title="Overview">
      {seen.map(({ title, Component }) => (
        <Section key={title} title={title}>
          <Component />
        </Section>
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

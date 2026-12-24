// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Drift } from "../api/schema.gen";
import type { State } from "../ui/Badge";

/** What is told of one kind of Drift, or of a condition that is shown beside it. */
interface DriftKind {
  readonly name: string;
  /** What ends it (docs/architecture/04-control-plane-and-gitops.md, "Drift detection"). */
  readonly ends: string;
  /** What the digest that runs, and the one that should, are to it. */
  readonly digests?: readonly [runs: string, expected: string];
}

export const driftKinds: Readonly<Record<Drift["kind"], DriftKind>> = {
  laggard: {
    name: "Laggard",
    ends: "Ruralz Control delivers the assignment again, once, then quarantines the Node.",
    digests: ["Runs", "Assigned"],
  },
  lkg: {
    name: "Last-Known-Good",
    ends: "Ruralz Control promotes the Revision again with the Node's next heartbeat.",
    digests: ["Keeps", "Promoted"],
  },
  tampering: {
    name: "Local tampering",
    ends: "A Snapshot replaces what the Node runs; another failure within 24 hours quarantines it.",
    digests: ["Runs", "Assigned"],
  },
  "git-divergence": {
    name: "Git divergence",
    ends: "It is only reported: it lasts until the change that the source promoted last is delivered again.",
    digests: ["Serves", "Promoted last"],
  },
  "failed-build": {
    name: "Failed build",
    ends: "The Environment keeps what it runs until a change of its source builds.",
  },
  "schema-skew": {
    name: "Schema skew",
    ends: "The Node needs a newer ruralzd to serve what its Cluster runs.",
    digests: ["Runs", "Needs to run"],
  },
  "version-skew": {
    name: "Version skew",
    ends: "Nodes run the minor version of Ruralz Control or the one before, and none newer than the Control Store version.",
  },
  "process-configuration": {
    name: "Another process configuration",
    ends: "It lasts until the replica starts with the leader's configuration, or the leader with this one.",
    digests: ["Applies", "The leader applies"],
  },
};

/** What each severity is called. */
export const severities: Readonly<Record<Drift["severity"], State>> = {
  critical: { tone: "bad", text: "Critical" },
  warning: { tone: "warn", text: "Warning" },
};

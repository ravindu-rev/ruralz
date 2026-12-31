// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type {
  Author,
  ClusterDetail,
  Condition,
  EnvironmentDetail,
  Grant,
  Node,
  NodeStatus,
  PromotionDetail,
  RevisionDetail,
  Role,
  RolloutDetail,
  Source,
} from "../api/schema.gen";
import type { Diff } from "../control/diff";
import { inMinutes } from "./browser";
import { healthOf } from "./data";
import { FakeServer } from "./server";

/** Returns a value without some of its members. */
export function omit<T, K extends keyof T>(value: T, ...names: readonly K[]): Omit<T, K> {
  const rest = { ...value };
  for (const name of names) {
    Reflect.deleteProperty(rest as object, name);
  }
  return rest;
}

/** Returns a Revision's digest whose display form repeats a hexadecimal digit, rev-aaaaaaaaaaaa. */
export function digestOf(digit: string): string {
  return `sha256:${digit.repeat(64)}`;
}

/** Returns a role bound to an Environment. */
export function inEnvironment(role: Role, name: string): Grant {
  return { role, scope: { kind: "environment", name } };
}

/** Returns a role bound to a Cluster. */
export function inCluster(role: Role, name: string): Grant {
  return { role, scope: { kind: "cluster", name } };
}

const ana: Author = { user: "ana", name: "Ana", email: "ana@shop.example", verified: true };

/** Returns a commit of the shop's repository by ana, verified, with what a test changes of it. */
export function sourceOf(change: Partial<Source> = {}): Source {
  return {
    kind: "git",
    name: "https://git.shop.example/bundle.git",
    path: "prod",
    ref: "0123456789abcdef0123456789abcdef01234567",
    subject: "Raise the timeout",
    time: inMinutes(-60),
    authors: [ana],
    ...change,
  };
}

/** The conditions of a change that every Cluster runs. */
export const programmed: readonly Condition[] = [
  { type: "Accepted", status: "True", reason: "Accepted" },
  { type: "ResolvedRefs", status: "True", reason: "ResolvedRefs" },
  { type: "Programmed", status: "True", reason: "Programmed" },
];

/** Returns an Environment with one Cluster that runs its newest Revision. */
export function environmentOf(
  name: string,
  change: Partial<EnvironmentDetail> = {},
): EnvironmentDetail {
  return {
    name,
    spec: {},
    source: sourceOf(),
    at: inMinutes(-60),
    revision: digestOf("a"),
    clusters: [{ name: `${name}-eu`, promoted: digestOf("a") }],
    mixed: false,
    conditions: programmed,
    promotions: [],
    builds: [
      {
        id: "01J9ZK3M7Q8R2T4V6X8Y0A1B00",
        source: sourceOf(),
        at: inMinutes(-59),
        schemaLevels: { "ruralz/v1alpha1": 2 },
        digest: digestOf("a"),
      },
    ],
    ...change,
  };
}

/** Returns a Cluster of prod whose two Nodes run its newest Revision, rev-aaaaaaaaaaaa. */
export function clusterOf(name: string, change: Partial<ClusterDetail> = {}): ClusterDetail {
  const target = (digit: string, minutes: number) => ({
    digest: digestOf(digit),
    rollout: `01J9ZK3M7Q8R2T4V6X8Y0A1B0${digit.toUpperCase()}`,
    at: inMinutes(minutes),
    source: sourceOf(),
    tombstoned: false,
  });
  return {
    name,
    environment: "prod",
    spec: { environment: "prod" },
    source: sourceOf(),
    at: inMinutes(-600),
    strategy: "canary",
    promoted: digestOf("a"),
    assigned: digestOf("a"),
    nodeCount: 2,
    connected: 2,
    running: [{ digest: digestOf("a"), nodes: 2 }],
    conditions: programmed,
    targets: [target("a", -50), target("b", -500), target("c", -5000)],
    ...change,
  };
}

/** Returns a Node of prod-eu that acknowledged what it is assigned, rev-aaaaaaaaaaaa. */
export function nodeOf(change: Partial<Node> = {}, status: Partial<NodeStatus> = {}): Node {
  const assignment = {
    storeEpoch: "2026-12-01T09:00:00.000000001Z",
    assignmentSeq: 7,
    digest: digestOf("a"),
  };
  return {
    nodeId: "01J9ZK3M7Q8R2T4V6X8Y0A1N01",
    cluster: "prod-eu",
    environment: "prod",
    state: "connected",
    admission: "01J9ZK3M7Q8R2T4V6X8Y0A1T01",
    enrolledAt: inMinutes(-6_000),
    certificateNotAfter: inMinutes(40_000),
    status: {
      replica: "control-a",
      connected: true,
      connectedAt: inMinutes(-100),
      lastSeen: inMinutes(0),
      binaryVersion: "0.2.0",
      schemaLevels: { "ruralz/v1alpha1": 2 },
      ready: true,
      draining: false,
      activeDigest: digestOf("a"),
      activeSigningKeyId: digestOf("5"),
      lkgDigest: digestOf("a"),
      lkgSigningKeyId: digestOf("5"),
      anchorSetVersion: "2026-12-01T09:00:00.000000001Z",
      revocationSeq: 12,
      delivery: "settled",
      owed: assignment,
      acked: assignment,
      ...status,
    },
    ...change,
  };
}

/** Returns a Rollout of rev-aaaaaaaaaaaa to prod-eu that has reached its canary. */
export function rolloutOf(change: Partial<RolloutDetail> = {}): RolloutDetail {
  return {
    id: "01J9ZK3M7Q8R2T4V6X8Y0A1B2C",
    cluster: "prod-eu",
    environment: "prod",
    digest: digestOf("a"),
    previous: digestOf("b"),
    promotion: "01J9ZK3M7Q8R2T4V6X8Y0A1B1P",
    source: sourceOf(),
    state: "canary",
    strategy: "canary",
    at: inMinutes(-30),
    updatedAt: inMinutes(-20),
    startedAt: inMinutes(-29),
    nodes: 20,
    batches: 2,
    dispatched: 1,
    baseline: { requests: 12_000, serverErrors: 12, from: "previous-revision" },
    plan: [
      {
        nodes: 2,
        dispatched: true,
        acked: 2,
        waiting: 0,
        lagging: 0,
        requests: 1_000,
        serverErrors: 1,
        rejections: 0,
        gateEndsAt: inMinutes(5),
      },
      {
        nodes: 18,
        dispatched: false,
        acked: 0,
        waiting: 0,
        lagging: 0,
        requests: 0,
        serverErrors: 0,
        rejections: 0,
      },
    ],
    gates: [],
    outstanding: [],
    outstandingCount: 0,
    ...change,
  };
}

/** Returns the promotion of rev-aaaaaaaaaaaa to prod that waits for its first approval. */
export function promotionOf(change: Partial<PromotionDetail> = {}): PromotionDetail {
  return {
    id: "01J9ZK3M7Q8R2T4V6X8Y0A1B1P",
    kind: "revision",
    environment: "prod",
    digest: digestOf("a"),
    source: sourceOf(),
    state: "awaiting-approval",
    needs: 1,
    approvals: [],
    at: inMinutes(-40),
    updatedAt: inMinutes(-40),
    ...change,
  };
}

/** Returns a Revision of prod that a Cluster uses. */
export function revisionOf(digit: string, change: Partial<RevisionDetail> = {}): RevisionDetail {
  return {
    environment: "prod",
    digest: digestOf(digit),
    id: `rev-${digit.repeat(12)}`,
    recordedAt: inMinutes(-59),
    source: sourceOf(),
    signingKeyId: `sha256:${"5".repeat(64)}`,
    bytes: 20_480,
    schemaLevels: { "ruralz/v1alpha1": 2 },
    impacts: ["traffic"],
    grantsCapability: false,
    artifacts: [],
    signatures: [],
    inUse: true,
    tombstoned: false,
    conditions: programmed,
    environments: ["prod"],
    pinned: [],
    ...change,
  };
}

/** The diff that raises the timeout of an Upstream and moves a Route's rate limit. */
export const diff: Diff = {
  format: "ruralz.diff.v1",
  resources: [
    {
      kind: "Upstream",
      name: "orders",
      change: "modified",
      impact: ["traffic"],
      ops: [{ op: "replace", path: ["spec", "timeouts", "request"], from: "5s", to: "10s" }],
    },
  ],
  effective: [
    {
      route: "orders",
      phase: "onRequestHeaders",
      op: "move",
      policy: "limit",
      filterClass: "ratelimit.global",
      after: "keys",
    },
  ],
  summary: {
    changed: 1,
    added: 0,
    removed: 0,
    modified: 1,
    routeChainsChanged: 1,
    impact: ["traffic"],
  },
};

/** Lets a server answer for one Environment, prod, and its Cluster, prod-eu, which are well. */
export function withFleet(server: FakeServer): FakeServer {
  return server
    .on("replicas.health", () => healthOf(["a", "b", "c"]))
    .on("environments.list", () => ({ environments: [environmentOf("prod")] }))
    .on("environments.get", ({ path: { name } }) => environmentOf(name))
    .on("clusters.list", () => ({ clusters: [clusterOf("prod-eu")] }))
    .on("clusters.get", ({ path: { name } }) => clusterOf(name))
    .on("drift.list", () => ({ drift: [] }))
    .on("revisions.list", () => ({ revisions: [revisionOf("a"), revisionOf("b")] }))
    .on("revisions.get", ({ path: { digest } }) => revisionOf(digest.at(-1) ?? "a"))
    .on("revisions.diff", () => ({ ...diff }));
}

/** Returns that server for dan, who authored nothing, with some grants. */
export function fleetServer(...grants: readonly Grant[]): FakeServer {
  return withFleet(new FakeServer().signIn("dan", grants));
}

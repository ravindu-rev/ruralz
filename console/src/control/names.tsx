// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import type { OperationName } from "../api/schema.gen";
import { useRefusal } from "../app/context";
import type { Target } from "../app/permissions";
import { CopyButton } from "../ui/Copy";
import { revisionText } from "../ui/Digest";
import { Link } from "../ui/Link";
import { toCluster, toEnvironment, toNode, toPromotion, toRevision, toRollout } from "./places";

interface NamedProps {
  readonly to: string;
  /** The operation that the screen at the address reads. */
  readonly reads: OperationName;
  /** What it reads it of, undefined where a user who sees the name may read it. */
  readonly target: Target | undefined;
  readonly children: ReactNode;
}

/** A name that leads to the screen of what it names, for a user whose roles open that. */
function Named({ to, reads, target, children }: NamedProps) {
  return useRefusal(reads, target) === undefined ? <Link to={to}>{children}</Link> : children;
}

/** The longest name that stays on one line, which a browser would break after each hyphen. */
const wholeName = 24;

/** The name of a place in one piece where a narrow column has room for it. */
function Whole({ name }: { name: string }) {
  return name.length > wholeName ? name : <span className="whole">{name}</span>;
}

/** The name of an Environment. */
export function EnvironmentName({ name }: { name: string }) {
  return (
    <Named to={toEnvironment(name)} reads="environments.get" target={{ environment: name }}>
      <Whole name={name} />
    </Named>
  );
}

/** The name of a Cluster of an Environment. */
export function ClusterName({ name, environment }: { name: string; environment: string }) {
  return (
    <Named to={toCluster(name)} reads="clusters.get" target={{ environment, cluster: name }}>
      <Whole name={name} />
    </Named>
  );
}

/** What names a Node or a Rollout. */
interface InClusterProps {
  readonly id: string;
  readonly environment: string;
  readonly cluster: string;
}

/** The node.id of a Node. */
export function NodeName({ id, environment, cluster }: InClusterProps) {
  return (
    <Named to={toNode(id)} reads="nodes.get" target={{ environment, cluster }}>
      <code>{id}</code>
    </Named>
  );
}

/** The ID of a Rollout. */
export function RolloutName({ id, environment, cluster }: InClusterProps) {
  return (
    <Named to={toRollout(id)} reads="rollouts.get" target={{ environment, cluster }}>
      <code>{id}</code>
    </Named>
  );
}

/** What names a promotion; one of definitions has no Environment of its own. */
interface PromotionNameProps {
  readonly id: string;
  readonly environment?: string | undefined;
}

/** The ID of a promotion. */
export function PromotionName({ id, environment }: PromotionNameProps) {
  const target = environment === undefined ? undefined : { environment };
  return (
    <Named to={toPromotion(id)} reads="promotions.get" target={target}>
      <code>{id}</code>
    </Named>
  );
}

/** What names a Revision; without an Environment that recorded it, it leads nowhere. */
interface RevisionNameProps {
  readonly digest: string;
  readonly environment?: string | undefined;
}

/** A Revision in its display form, with the full digest to copy. */
export function RevisionName({ digest, environment }: RevisionNameProps) {
  const name = revisionText(digest);
  const code = <code title={digest}>{name}</code>;
  return (
    <span className="digest">
      {environment === undefined ? (
        code
      ) : (
        <Named to={toRevision(digest, environment)} reads="revisions.get" target={{ environment }}>
          {code}
        </Named>
      )}
      <CopyButton text={digest} what={`the digest of ${name}`} />
    </span>
  );
}

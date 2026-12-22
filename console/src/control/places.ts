// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { pathOf } from "../app/router";

/** The address of an Environment in the promotion chain. */
export function toEnvironment(name: string): string {
  return pathOf(["environments", "chain", name]);
}

/** The address of a promotion. */
export function toPromotion(id: string): string {
  return pathOf(["environments", "promotions", id]);
}

/** The address of the promotions of an Environment, or in a state. */
export function toPromotions(query: Readonly<Record<string, string>>): string {
  return pathOf(["environments", "promotions"], query);
}

/** The address of a Cluster. */
export function toCluster(name: string): string {
  return pathOf(["clusters", name]);
}

/** The address of the online keys and the anchor sets. */
export const toKeys = "/settings/keys";

/** The address of the revocation entries of a Cluster, or of a type. */
export function toRevocations(query: Readonly<Record<string, string>>): string {
  return pathOf(["revocations"], query);
}

/** The address of a Node. */
export function toNode(id: string): string {
  return pathOf(["nodes", id]);
}

/** The address of the Nodes of a Cluster, or in a state. */
export function toNodes(query: Readonly<Record<string, string>>): string {
  return pathOf(["nodes"], query);
}

/** The address of a Rollout. */
export function toRollout(id: string): string {
  return pathOf(["rollouts", id]);
}

/** The address of the Rollouts of a Cluster, of an Environment or in a state. */
export function toRollouts(query: Readonly<Record<string, string>>): string {
  return pathOf(["rollouts"], query);
}

/** The address of a Revision as an Environment recorded it. */
export function toRevision(digest: string, environment: string): string {
  return pathOf(["revisions", digest], { environment });
}

/** The address of the Revisions of an Environment. */
export function toRevisions(environment: string): string {
  return pathOf(["revisions"], { environment });
}

/** The address of the Plugins of a Revision that an Environment recorded. */
export function toPlugins(digest: string, environment: string): string {
  return pathOf(["plugins"], { environment, digest });
}

/** What a comparison of two Revisions compares, each as an Environment recorded it. */
export interface Compared {
  readonly from: string;
  readonly fromEnvironment: string;
  readonly to: string;
  readonly environment: string;
}

/** The address of a comparison of two Revisions. */
export function toComparison(compared: Compared): string {
  return pathOf(["revisions", "compare"], { ...compared });
}

/** The address of the Bundle of an Environment in the editor, or of one of its files. */
export function toEditor(environment: string, file = ""): string {
  return pathOf(["editor", environment], { file });
}

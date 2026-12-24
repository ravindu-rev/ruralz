// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Answer } from "../api/client";
import type { Resource } from "../api/schema.gen";

/** The kinds of a Bundle (docs/_meta/foundation-pack.md, "Resource model"). */
export const bundleKinds = [
  "AIModel",
  "AIProvider",
  "Consumer",
  "Gateway",
  "Plugin",
  "Policy",
  "Route",
  "Upstream",
] as const;

/** A resource of a Revision in its canonical form, which every recorded one has. */
export interface BundleResource {
  readonly kind: string;
  readonly metadata: { readonly name: string };
  readonly spec?: Readonly<Record<string, unknown>>;
}

/** Returns the resource that an answer holds. */
export function resourceOf({ resource }: Resource): BundleResource {
  return resource as unknown as BundleResource;
}

/** Takes the resources out of a page. */
export function resourcesOf(page: Answer<"revisions.resources.list">): readonly BundleResource[] {
  return page.resources.map(resourceOf);
}

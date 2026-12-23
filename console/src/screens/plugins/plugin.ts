// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Environment } from "../../api/schema.gen";
import type { BundleResource } from "../../control/resource";
import { sizeText } from "../../ui/count";

/** The spec of a Plugin as a Revision holds it, which its validation has checked. */
export interface PluginSpec {
  readonly image: string;
  readonly abi: string;
  readonly phases: readonly string[];
  /** What it may do, missing for nothing. */
  readonly capabilities?: readonly string[];
  readonly limits?: {
    /** In bytes, or as the Bundle writes it, such as 16Mi. */
    readonly memoryBytes?: number | string;
    readonly timeout?: string;
  };
}

/** Returns what a Plugin of a Revision is. */
export function specOf({ spec }: BundleResource): PluginSpec {
  return spec as unknown as PluginSpec;
}

/** The parts of the reference that names a Plugin's artifact. */
export interface Image {
  /** The registry and the repository. */
  readonly name: string;
  /** What the author calls this version, which decides nothing. */
  readonly tag: string | undefined;
  readonly digest: string;
}

/** Takes the reference of an artifact apart: REGISTRY/REPOSITORY[:TAG]@sha256:HEX. */
export function imageOf(reference: string): Image {
  const [before = "", digest = ""] = reference.split("@");
  const colon = before.lastIndexOf(":");
  const tagged = colon > before.lastIndexOf("/");
  return {
    name: tagged ? before.slice(0, colon) : before,
    tag: tagged ? before.slice(colon + 1) : undefined,
    digest,
  };
}

/** Returns what a Revision calls the artifact of an image: without its tag. */
export function artifactOf({ name, digest }: Image): string {
  const [registry = "", ...repository] = name.split("/");
  return `${[registry.toLowerCase(), ...repository].join("/")}@${digest}`;
}

/**
 * The Capabilities of high risk, since they show a Plugin what callers sign in with or send
 * (docs/architecture/05-wasm-plugin-system.md, "Deny-by-default").
 */
export const highRisk: ReadonlySet<string> = new Set(["credentials.read", "request.body.read"]);

/** Returns the limits of a Plugin that its Bundle sets, empty for the defaults alone. */
export function limitsText({ limits = {} }: PluginSpec): string {
  const { memoryBytes, timeout } = limits;
  return [
    ...(memoryBytes === undefined
      ? []
      : [`${typeof memoryBytes === "number" ? sizeText(memoryBytes) : memoryBytes} of memory`]),
    ...(timeout === undefined ? [] : [`${timeout} a call`]),
  ].join(", ");
}

/**
 * Returns the Revision that stands for an Environment: the one that its first Cluster with a
 * complete Rollout was brought to, or before any the newest one.
 */
export function currentOf({ clusters, revision }: Environment): string | undefined {
  return clusters.find(({ promoted }) => promoted !== undefined)?.promoted ?? revision;
}

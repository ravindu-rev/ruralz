// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import {
  operations,
  roleIncludes,
  type Grant,
  type OperationName,
  type Principal,
  type Role,
  type Scope,
} from "../api/schema.gen";

/** The Environment and the Cluster an operation acts on. */
export interface Target {
  readonly environment?: string;
  readonly cluster?: string;
}

/** Reports whether a role is or includes another. */
export function includes(role: Role, need: Role): boolean {
  return role === need || roleIncludes[role].includes(need);
}

/** Reports whether a grant's scope covers a target; only the global scope covers none. */
function covers(scope: Scope, target: Target): boolean {
  switch (scope.kind) {
    case "global":
      return true;
    case "environment":
      return scope.name !== undefined && scope.name === target.environment;
    case "cluster":
      return scope.name !== undefined && scope.name === target.cluster;
  }
}

/** Reports whether grants give a role on a target, or globally without one. */
export function holds(grants: readonly Grant[], need: Role, target: Target = {}): boolean {
  return grants.some((grant) => includes(grant.role, need) && covers(grant.scope, target));
}

/** Reports whether a principal's own grants give another grant, role and scope. */
export function holdsGrant(principal: Principal, { role, scope }: Grant): boolean {
  switch (scope.kind) {
    case "global":
      return holds(principal.grants, role);
    case "environment":
      return holds(principal.grants, role, { environment: scope.name ?? "" });
    case "cluster":
      return holds(principal.grants, role, { cluster: scope.name ?? "" });
  }
}

/**
 * Returns why a principal may not call an operation, or undefined when it may, by the rules the
 * server enforces: a scoped operation needs its role on the target, or anywhere when no target is
 * named, as to open a list, and any other operation needs it globally. The answer only decides
 * what the Console offers; the server checks every request itself.
 */
export function refusal(
  principal: Principal,
  name: OperationName,
  target?: Target,
): string | undefined {
  const { role, scoped } = operations[name];
  if (role === "") {
    return undefined;
  }
  const anywhere = scoped && target === undefined;
  const allowed = anywhere
    ? principal.grants.some((grant) => includes(grant.role, role))
    : holds(principal.grants, role, scoped ? target : undefined);
  return allowed
    ? undefined
    : `Needs the ${role} role${scoped ? where(target) : ", bound globally"}.`;
}

/** Names the scopes that would grant a scoped operation on a target. */
function where(target: Target = {}): string {
  const names = [
    ...(target.cluster === undefined ? [] : [`Cluster ${target.cluster}`]),
    ...(target.environment === undefined ? [] : [`Environment ${target.environment}`]),
  ];
  return names.length === 0 ? "" : ` for ${names.join(" or ")}`;
}

/** Reports whether a principal may call any of the operations. */
export function mayAny(principal: Principal, names: readonly OperationName[]): boolean {
  return names.some((name) => refusal(principal, name) === undefined);
}

/** Names a scope, such as "global" or "Cluster prod-eu". */
export function scopeText(scope: Scope): string {
  switch (scope.kind) {
    case "global":
      return "global";
    case "environment":
      return `Environment ${scope.name ?? ""}`;
    case "cluster":
      return `Cluster ${scope.name ?? ""}`;
  }
}

/** Describes a grant, such as "operator (Cluster prod-eu)". */
export function grantText(grant: Grant): string {
  return `${grant.role} (${scopeText(grant.scope)})`;
}

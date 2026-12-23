// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from "vitest";
import type { Grant, OperationName, Principal, Role } from "../api/schema.gen";
import {
  grantText,
  holds,
  holdsGrant,
  includes,
  mayAny,
  refusal,
  scopeText,
  type Target,
} from "./permissions";

const global = (role: Role): Grant => ({ role, scope: { kind: "global" } });
const cluster = (role: Role, name: string): Grant => ({ role, scope: { kind: "cluster", name } });
const environment = (role: Role, name: string): Grant => ({
  role,
  scope: { kind: "environment", name },
});

function user(...grants: readonly Grant[]): Principal {
  return { kind: "session", user: "ann", grants };
}

describe("includes", () => {
  test.each<[Role, readonly Role[]]>([
    ["viewer", ["viewer"]],
    ["operator", ["viewer", "operator"]],
    ["editor", ["viewer", "editor"]],
    ["approver", ["approver"]],
    ["security-admin", ["viewer", "security-admin"]],
    ["admin", ["viewer", "operator", "editor", "security-admin", "admin", "auditor"]],
    ["auditor", ["auditor"]],
  ])("%s holds %j and no other", (role, held) => {
    const every: Role[] = [
      "viewer",
      "operator",
      "editor",
      "approver",
      "security-admin",
      "admin",
      "auditor",
    ];
    expect(every.filter((need) => includes(role, need))).toEqual(held);
  });
});

describe("holds", () => {
  const prod: Target = { environment: "prod", cluster: "prod-eu" };
  test.each<[string, Grant, Target | undefined, boolean]>([
    ["a global grant on everything", global("operator"), prod, true],
    ["a global grant globally", global("operator"), undefined, true],
    ["an Environment's grant on its Clusters", environment("operator", "prod"), prod, true],
    ["an Environment's grant on no other", environment("operator", "staging"), prod, false],
    ["an Environment's grant not globally", environment("operator", "prod"), undefined, false],
    ["a Cluster's grant on it", cluster("operator", "prod-eu"), prod, true],
    ["a Cluster's grant on no other", cluster("operator", "prod-us"), prod, false],
    [
      "a Cluster's grant not on its Environment",
      cluster("operator", "prod-eu"),
      { environment: "prod" },
      false,
    ],
    ["a role that includes the needed one", global("admin"), prod, true],
    ["a role that does not", global("viewer"), prod, false],
  ])("%s", (_, grant, target, want) => {
    expect(holds([grant], "operator", target)).toBe(want);
  });
});

describe("holdsGrant", () => {
  test.each<[string, Principal, Grant, boolean]>([
    ["a global grant gives any scope", user(global("admin")), cluster("operator", "a"), true],
    ["the same scope", user(environment("editor", "prod")), environment("viewer", "prod"), true],
    ["the same Cluster", user(cluster("editor", "a")), cluster("viewer", "a"), true],
    ["a scope gives no wider one", user(cluster("viewer", "a")), global("viewer"), false],
    ["admin gives no approver", user(global("admin")), global("approver"), false],
  ])("%s", (_, principal, grant, want) => {
    expect(holdsGrant(principal, grant)).toBe(want);
  });
});

describe("refusal", () => {
  test.each<[string, Principal, OperationName, Target | undefined, string | undefined]>([
    ["no role is needed", user(), "session.get", undefined, undefined],
    ["the role is global", user(global("viewer")), "replicas.health", undefined, undefined],
    [
      "the role is bound for less than an unscoped operation needs",
      user(environment("viewer", "prod")),
      "replicas.health",
      undefined,
      "Needs the viewer role, bound globally.",
    ],
    [
      "a target does not change what an unscoped operation needs",
      user(cluster("viewer", "a")),
      "replicas.health",
      { cluster: "a" },
      "Needs the viewer role, bound globally.",
    ],
    [
      "a scoped operation opens with the role for anything",
      user(cluster("viewer", "a")),
      "openapi.get",
      undefined,
      undefined,
    ],
    [
      "a scoped operation needs the role on its target",
      user(cluster("viewer", "a")),
      "openapi.get",
      { cluster: "b", environment: "prod" },
      "Needs the viewer role for Cluster b or Environment prod.",
    ],
    [
      "a scoped operation without the role",
      user(global("auditor")),
      "openapi.get",
      undefined,
      "Needs the viewer role.",
    ],
  ])("%s", (_, principal, name, target, want) => {
    expect(refusal(principal, name, target)).toBe(want);
  });
});

test("mayAny takes one of the operations", () => {
  const auditor = user(global("auditor"));
  expect(mayAny(auditor, ["replicas.list", "audit.list"])).toBe(true);
  expect(mayAny(auditor, ["replicas.list", "access.get"])).toBe(false);
  expect(mayAny(auditor, [])).toBe(false);
});

test("scopes and grants are named", () => {
  expect(scopeText({ kind: "global" })).toBe("global");
  expect(scopeText({ kind: "environment", name: "prod" })).toBe("Environment prod");
  expect(grantText(cluster("operator", "prod-eu"))).toBe("operator (Cluster prod-eu)");
});

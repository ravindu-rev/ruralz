// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { csrfCookie, type Answer, type Input } from "../api/client";
import {
  operations,
  roleIncludes,
  type Grant,
  type Operation,
  type OperationName,
  type Principal,
  type Problem,
} from "../api/schema.gen";
import { inMinutes, now } from "./browser";

/** Answers an operation; a refusal is a Response from refuse. */
type Handler<O extends OperationName> = (
  input: Input<O>,
) => Answer<O> | Response | Promise<Answer<O> | Response>;

/** One request the server got. */
export interface Call {
  readonly name: OperationName;
  readonly input: { path: Record<string, string>; query: Record<string, string>; body: unknown };
  readonly headers: Headers;
}

/** Returns the answer that refuses a request, a problem document. */
export function refuse(
  status: number,
  code: string,
  detail: string,
  more: Partial<Problem> & { retryAfter?: number } = {},
): Response {
  const { retryAfter, ...members } = more;
  const problem: Problem = { title: "Refused", status, code, detail, requestId: "r-1", ...members };
  return answer(
    status,
    problem,
    retryAfter === undefined ? {} : { "Retry-After": `${retryAfter}` },
  );
}

/** Returns an answer with a JSON body, or without one. */
export function answer(
  status: number,
  value?: unknown,
  headers: Readonly<Record<string, string>> = {},
): Response {
  const body = value === undefined ? null : JSON.stringify(value);
  return new Response(body, { status, headers: { Date: new Date(now).toUTCString(), ...headers } });
}

/**
 * Ruralz Control as the Console sees it, on fetch: it checks the session, the CSRF header, the
 * role and the step-up code of every request as internal/control/rest does, by the generated
 * operation table, and answers with what the test gave it. The compiler holds those answers to the
 * OpenAPI document.
 */
export class FakeServer {
  /** The page's cookies, as the browser would keep them. */
  cookies = "";
  /** Who the session is, undefined for none. */
  principal: Principal | undefined;
  /** What was called, in order. */
  readonly calls: Call[] = [];
  readonly #handlers = new Map<OperationName, Handler<never>>();
  #codes = 0;
  #valid = new Set<string>();

  constructor() {
    this.on("session.get", () => this.principal ?? refuse(401, "RZ-CP-026", "no session"));
    this.on("session.create", ({ body: { user } }) => {
      this.signIn(user, this.principal?.grants ?? []);
      return { user, expires: inMinutes(8 * 60) };
    });
    this.on("session.delete", () => {
      this.principal = undefined;
      this.cookies = "";
      return undefined;
    });
  }

  /** Answers an operation from now on. */
  on<O extends OperationName>(name: O, handler: Handler<O>): this {
    this.#handlers.set(name, handler);
    return this;
  }

  /** Begins a session with some grants. */
  signIn(user: string, grants: readonly Grant[]): this {
    this.principal = { kind: "session", user, grants, expires: inMinutes(8 * 60) };
    this.cookies = `theme=dark; ${csrfCookie}=csrf-of-${user}`;
    return this;
  }

  /** Returns a TOTP code that works once. */
  code(): string {
    this.#codes += 1;
    const code = String(100_000 + this.#codes);
    this.#valid.add(code);
    return code;
  }

  /** Returns the inputs an operation was called with. */
  inputs(name: OperationName): Call["input"][] {
    return this.calls.filter((call) => call.name === name).map(({ input }) => input);
  }

  /** Handles a request as the browser's fetch would. */
  readonly fetch = async (target: RequestInfo | URL, init: RequestInit = {}): Promise<Response> => {
    const url = new URL(target instanceof Request ? target.url : target, window.location.href);
    const { name, path } = route(init.method ?? "GET", url.pathname);
    const headers = new Headers(init.headers);
    const query = Object.fromEntries(url.searchParams);
    const body: unknown = typeof init.body === "string" ? JSON.parse(init.body) : undefined;
    const input = { path, query, body };
    this.calls.push({ name, input, headers });
    const value = this.#check(operations[name], headers) ?? (await this.#answer(name, input));
    init.signal?.throwIfAborted();
    if (value instanceof Response) {
      return value;
    }
    return answer(value === undefined ? 204 : 200, value);
  };

  #answer(name: OperationName, input: Call["input"]): unknown {
    const handler = this.#handlers.get(name);
    if (handler === undefined) {
      throw new Error(`the test gives no answer to ${name}`);
    }
    return handler(input);
  }

  #check(operation: Operation, headers: Headers): Response | undefined {
    if (operation.public) {
      return undefined;
    }
    const { principal } = this;
    if (principal === undefined) {
      return refuse(401, "RZ-CP-026", "no credential");
    }
    if (
      operation.method !== "GET" &&
      headers.get("X-Ruralz-CSRF") !== `csrf-of-${principal.user}`
    ) {
      return refuse(403, "RZ-CP-007", "the CSRF header is missing or wrong");
    }
    const { role } = operation;
    const allowed = principal.grants.some(
      (grant) =>
        (operation.scoped || grant.scope.kind === "global") &&
        role !== "" &&
        [grant.role, ...roleIncludes[grant.role]].includes(role),
    );
    if (role !== "" && !allowed) {
      return refuse(403, "RZ-CP-007", `needs ${role}`);
    }
    if (operation.stepUp && !this.#valid.delete(headers.get("X-Ruralz-TOTP") ?? "")) {
      return refuse(403, "RZ-CP-007", "needs a fresh TOTP code", { stepUp: true });
    }
    return undefined;
  }
}

/** Finds the operation of a request, with its path parameters. */
function route(
  method: string,
  path: string,
): Pick<Call, "name"> & { path: Record<string, string> } {
  for (const name of Object.keys(operations) as OperationName[]) {
    const operation = operations[name];
    const pattern = operation.path.replaceAll(/\{([^}]+)\}/g, "(?<$1>[^/]+)");
    const match = new RegExp(`^${pattern}$`).exec(path);
    if (operation.method === method && match !== null) {
      const params = Object.entries(match.groups ?? {});
      return {
        name,
        path: Object.fromEntries(params.map(([key, value]) => [key, decodeURIComponent(value)])),
      };
    }
  }
  throw new Error(`no operation is ${method} ${path}`);
}

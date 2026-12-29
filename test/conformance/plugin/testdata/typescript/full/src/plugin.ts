// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/**
 * The TypeScript PDK's conformance guest: every Host Function through the PDK,
 * in every Phase, the case a request's `x-case` header names. It reports what
 * it reads as log lines `key=value`, which the suite compares
 * (test/conformance/plugin).
 */

import {
  Alg,
  CANNOT_DECIDE,
  CONTINUE,
  ConsumerInfoField,
  END_STREAM,
  Err,
  HostError,
  Key,
  Level,
  RESPOND,
  RequestInfoField,
  clockNow,
  consumerInfo,
  contextGet,
  contextSet,
  decodeText,
  digest,
  hmac,
  log,
  metricAdd,
  randomBytes,
  readChunk,
  removeRequestHeader,
  replaceChunk,
  replaceRequestBody,
  replaceResponseBody,
  requestBody,
  requestHeader,
  requestHeaders,
  requestInfo,
  responseBody,
  responseHeader,
  sendResponse,
  setRequestHeader,
  setResponseHeader,
  stateGet,
  stateIncr,
} from "@ruralz/pdk";
import type { PhaseResult } from "@ruralz/pdk";

/** What `configure` receives: the secret's value and the key handles. */
interface Config {
  readonly token: string;
  readonly signer: number;
  readonly es: number;
}

let config: Config = { token: "", signer: 0, es: 0 };

export function configure(value: unknown): void {
  config = value as Config;
}

function report(key: string, value: string): void {
  log(Level.Info, `${key}=${value}`);
}

/** The name the suite gives each error of the ABI. */
const errors: Record<Err, string> = {
  [Err.Absent]: "absent",
  [Err.Phase]: "phase",
  [Err.Budget]: "budget",
  [Err.Limit]: "limit",
  [Err.Unavailable]: "unavailable",
  [Err.Invalid]: "invalid",
  [Err.Denied]: "denied",
  [Err.Unspecified]: "error",
};

/** Reports what `read` returns, or the error it throws. */
function attempt(key: string, read: () => unknown): void {
  try {
    const value = read();
    // Only the functions that change something return nothing.
    report(key, value === undefined ? "" : String(value));
  } catch (error) {
    if (!(error instanceof HostError)) {
      throw error;
    }
    report(key, `!${errors[error.code]}`);
  }
}

/** Marks a value that is absent, for which the PDK throws no error. */
function present<T>(value: T | undefined): T | string {
  return value === undefined ? `!${errors[Err.Absent]}` : value;
}

function hex(bytes: Uint8Array): string {
  return Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
}

function upper(bytes: Uint8Array): string {
  return decodeText(bytes).toUpperCase();
}

export function onRequestHeaders(): PhaseResult {
  switch (requestHeader("x-case")) {
    case "info":
      for (const field of Object.values(RequestInfoField)) {
        attempt(`info.${field}`, () => requestInfo(field));
      }
      break;
    case "headers":
      attempt("get", () => present(requestHeader("x-one")));
      attempt("authlen", () => present(requestHeader("authorization")?.length));
      attempt("missing", () => present(requestHeader("x-missing")));
      attempt("list", () =>
        requestHeaders()
          .map((h) => `${h.name}:${h.value}`)
          .join(),
      );
      attempt("set", () => setRequestHeader("x-set", "yes"));
      attempt("longvalue", () => setRequestHeader("x-set", "v".repeat(8 * 1024 + 1)));
      attempt("remove", () => removeRequestHeader("x-gone"));
      attempt("badname", () => setRequestHeader("bad name", "v"));
      break;
    case "consumer":
      for (const field of Object.values(ConsumerInfoField)) {
        attempt(`consumer.${field}`, () => present(consumerInfo(field)));
      }
      break;
    case "respond":
      sendResponse(451, "blocked");
      return RESPOND;
    case "context":
      attempt("set", () => contextSet("k", "v1"));
      break;
    case "context-fresh":
      attempt("ctx", () => present(contextGet("k")));
      break;
    case "state":
      attempt("incr", () => stateIncr("hits", 2, 60000));
      break;
    case "state-get":
      attempt("get", () => present(stateGet("hits")));
      break;
    case "state-budget":
      stateIncr("hits", 1, 60000);
      attempt("second", () => present(stateGet("hits")));
      break;
    case "metric":
      attempt("ok", () => metricAdd("hits", 1));
      attempt("bad", () => metricAdd("Bad Name", 1));
      attempt("negative", () => metricAdd("hits", -1));
      break;
    case "crypto":
      crypto();
      break;
    case "clock":
      attempt("now", clockNow);
      attempt("random", () => hex(randomBytes(4)));
      break;
    case "log":
      log(Level.Debug, "level-debug");
      log(Level.Warn, "level-warn");
      log(Level.Error, "level-error");
      break;
    case "secret":
      report("token", config.token);
      break;
    case "trap":
      throw new Error("conformance trap");
    case "deadline":
      return forever();
    case "parked":
      attempt("get", () => present(stateGet("parked")));
      return forever();
    case "memory":
      report("len", String(new Uint8Array(64 << 20).fill(1).length));
      break;
    case "advisory":
      attempt("missing", () => present(requestHeader("x-missing")));
      break;
  }
  return CONTINUE;
}

function forever(): never {
  for (;;);
}

function crypto(): void {
  const { signer, es } = config;
  const raw = JSON.stringify(config);
  attempt("digest", () => hex(digest(Alg.Sha256, "abc")));
  attempt("hmac", () => hex(hmac(Alg.Sha256, "key", "abc")));
  attempt("keyhmac", () => hex(new Key(signer).hmac("abc")));
  const key = new Key(es);
  const signature = key.sign("abc");
  report("signlen", String(signature.length));
  // A signature that does not match is ERR_INVALID in the ABI.
  report("verify", key.verify("abc", signature) ? "ok" : "!invalid");
  report("verifybad", key.verify("abd", signature) ? "ok" : "!invalid");
  attempt("unknownkey", () => new Key(99).hmac("abc"));
  report("handles", `${signer},${es}`);
  report("keyless", String(!raw.includes("PRIVATE KEY") && !raw.includes("hmac-secret")));
}

export function onRequestBody(): PhaseResult {
  if (requestHeader("x-case") === "body") {
    const body = requestBody();
    report("len", String(body.length));
    attempt("replace", () => replaceRequestBody(upper(body)));
  }
  return CONTINUE;
}

export function onRoute(): PhaseResult {
  return CONTINUE;
}

export function onUpstreamRequest(): PhaseResult {
  if (requestHeader("x-case") === "upstream") {
    attempt("set", () => setRequestHeader("x-leg", "1"));
  }
  return CONTINUE;
}

export function onUpstreamResponseHeaders(): PhaseResult {
  if (requestHeader("x-case") === "response") {
    attempt("up", () => present(responseHeader("x-up")));
    attempt("set", () => setResponseHeader("x-seen", "1"));
  }
  return CONTINUE;
}

export function onUpstreamResponseBody(): PhaseResult {
  if (requestHeader("x-case") === "response") {
    const body = responseBody();
    report("body", decodeText(body));
    attempt("replace", () => replaceResponseBody(upper(body)));
  }
  return CONTINUE;
}

export function onResponse(): PhaseResult {
  switch (requestHeader("x-case")) {
    case "response":
      attempt("final", () => setResponseHeader("x-final", "1"));
      break;
    case "context":
      attempt("ctx", () => present(contextGet("k")));
      break;
    case "sticky":
      // request_header_set is not valid in onResponse: ERR_PHASE is sticky, so
      // the call fails whatever the guest returns.
      try {
        setRequestHeader("x", "y");
      } catch {
        return CONTINUE;
      }
      break;
  }
  return CONTINUE;
}

export function onLog(): PhaseResult {
  return CONTINUE;
}

export function onChunk(): PhaseResult {
  const { data, direction } = readChunk();
  report("chunk", decodeText(data));
  report("dir", String(direction));
  attempt("replace", () => replaceChunk(upper(data)));
  return decodeText(data) === "end" ? END_STREAM : CONTINUE;
}

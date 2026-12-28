// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/**
 * The TypeScript plugin development kit of Plugin ABI v1, `ruralz.plugin.v1`
 * (docs/architecture/05-wasm-plugin-system.md "SDK matrix"). A Plugin exports
 * one function per Phase it implements, named as the Phase, and `configure`
 * when it takes a config:
 *
 * ```ts
 * import { CONTINUE, RESPOND, requestHeader, sendResponse } from "@ruralz/pdk";
 * import type { PhaseResult } from "@ruralz/pdk";
 *
 * export function onRequestHeaders(): PhaseResult {
 *   if (requestHeader("x-country") === "AQ") {
 *     sendResponse(403, "denied");
 *     return RESPOND;
 *   }
 *   return CONTINUE;
 * }
 * ```
 *
 * `ruralz plugin build` runs it on a JavaScript engine that holds the
 * ECMAScript language and these functions: there is no Node.js, browser or
 * network API. Every Host Function has one function here. One that reads a
 * value which may be absent returns `undefined` for it; every other error of
 * a Host Function throws a {@link HostError} with the ABI's constant. Module
 * variables last as long as the instance, which serves many requests.
 *
 * @module
 */

import { chunk_read } from "ruralz:chunk_read";
import { chunk_replace } from "ruralz:chunk_replace";
import { clock_now } from "ruralz:clock_now";
import { consumer_info } from "ruralz:consumer_info";
import { context_get } from "ruralz:context_get";
import { context_set } from "ruralz:context_set";
import { crypto_digest } from "ruralz:crypto_digest";
import { crypto_hmac } from "ruralz:crypto_hmac";
import { crypto_key_hmac } from "ruralz:crypto_key_hmac";
import { crypto_key_sign } from "ruralz:crypto_key_sign";
import { crypto_key_verify } from "ruralz:crypto_key_verify";
import { HostError as EngineError, text_decode, text_encode } from "ruralz:engine";
import { log as writeLog } from "ruralz:log";
import { metric_add } from "ruralz:metric_add";
import { random_bytes } from "ruralz:random_bytes";
import { request_body_read } from "ruralz:request_body_read";
import { request_body_replace } from "ruralz:request_body_replace";
import { request_header_get } from "ruralz:request_header_get";
import { request_header_remove } from "ruralz:request_header_remove";
import { request_header_set } from "ruralz:request_header_set";
import { request_headers_list } from "ruralz:request_headers_list";
import { request_info } from "ruralz:request_info";
import { response_body_read } from "ruralz:response_body_read";
import { response_body_replace } from "ruralz:response_body_replace";
import { response_header_get } from "ruralz:response_header_get";
import { response_header_set } from "ruralz:response_header_set";
import { response_send } from "ruralz:response_send";
import { state_get } from "ruralz:state_get";
import { state_incr } from "ruralz:state_incr";

import { Err } from "./abi/index.js";
import type { Alg, ConsumerInfoField, Direction, Level, RequestInfoField } from "./abi/index.js";

export { Alg, ConsumerInfoField, Direction, Err, Level, RequestInfoField } from "./abi/index.js";

/** Bytes to pass to the host: a string stands for its UTF-8. */
export type Data = string | Uint8Array;

/** Bytes from the host, which the Plugin may keep and change. */
export type Bytes = Uint8Array<ArrayBuffer>;

/** Passes the request on. */
export const CONTINUE = 0;
/** Answers with the response an accepted {@link sendResponse} set. */
export const RESPOND = 1;
/** Ends the stream after this chunk, in `onChunk`. */
export const END_STREAM = 2;
/** Applies the Policy's `failureMode`. */
export const CANNOT_DECIDE = -1;

/** What the function of a Phase returns. */
export type PhaseResult =
  typeof CONTINUE | typeof RESPOND | typeof END_STREAM | typeof CANNOT_DECIDE;

/** The Phases, each the name of the function a Plugin exports for it. */
export type Phase =
  | "onRequestHeaders"
  | "onRequestBody"
  | "onRoute"
  | "onUpstreamRequest"
  | "onUpstreamResponseHeaders"
  | "onUpstreamResponseBody"
  | "onResponse"
  | "onLog"
  | "onChunk";

/**
 * The function of a Phase. It may be `async`, although no Host Function
 * waits: every promise settles before the call ends, or never. An error of
 * the host it does not catch is `CANNOT_DECIDE`; any other uncaught exception
 * traps, which fails the call with RZ-PLG-001 and discards the instance. Both
 * leave a line in the guest log when the Plugin holds `log.write`.
 */
export type PhaseHandler = () => PhaseResult | Promise<PhaseResult>;

/**
 * The function `configure`, which receives the Policy's config: the value the
 * `configSchema` describes, with each `x-ruralz-secret` field's value and each
 * `x-ruralz-key` field's handle, for a {@link Key}, in place of its reference.
 * It refuses the config by returning `false` or by throwing, which fails the
 * activation. A Plugin without it accepts every config.
 */
export type ConfigHandler = (config: unknown) => boolean | void;

/** The error a Host Function returned. */
export interface HostError extends Error {
  readonly name: "HostError";
  /** The ABI's error. */
  readonly code: Err;
  /** The Host Function, by its name in the ABI. */
  readonly hostFunction: string;
}

/** The class of the errors Host Functions return, for `instanceof`. */
export const HostError = EngineError as abstract new (...args: never) => HostError;

/**
 * Reports whether `error` ends the Phase call: after `Err.Phase`, `Err.Budget`
 * or `Err.Denied` the host fails it whatever the Plugin returns.
 */
export function sticky(error: unknown): boolean {
  return (
    error instanceof HostError &&
    (error.code === Err.Phase || error.code === Err.Budget || error.code === Err.Denied)
  );
}

/** Writes one guest log line at `level` (`log.write`). */
export function log(level: Level, message: string): void {
  writeLog(level, message);
}

/**
 * Returns the host clock in Unix nanoseconds (`clock.read`). The language's own
 * clock, `Date`, reads it too.
 */
export function clockNow(): bigint {
  return clock_now();
}

/**
 * Returns `length` bytes of the host random source (`random.read`).
 * `Math.random` needs the same Capability, and is not fit for a secret.
 */
export function randomBytes(length: number): Bytes {
  return random_bytes(length);
}

/** Returns one request metadata field (`request.metadata.read`). */
export function requestInfo(field: RequestInfoField): string {
  return request_info(field);
}

/** One header field: a lowercased name and one value. */
export interface Header<Value = string> {
  readonly name: string;
  readonly value: Value;
}

/**
 * Returns the request header `name`, its values joined by a comma and a space;
 * `undefined` when the request has none, or when it is a credential header and
 * the Plugin lacks `credentials.read` (`request.headers.read`). Bytes that are
 * not UTF-8 read as U+FFFD: see {@link requestHeaderBytes}.
 */
export function requestHeader(name: string): string | undefined {
  return request_header_get(name, false);
}

/** Returns the request header `name` as {@link requestHeader} does, as received. */
export function requestHeaderBytes(name: string): Bytes | undefined {
  return request_header_get(name, true);
}

/**
 * Returns every request header field the Plugin may read, names lowercased, in
 * name order (`request.headers.read`).
 */
export function requestHeaders(): Header[] {
  return request_headers_list(false);
}

/** Returns the fields {@link requestHeaders} returns, each value as received. */
export function requestHeadersBytes(): Header<Bytes>[] {
  return request_headers_list(true);
}

/** Sets a request header (`request.headers.write`). */
export function setRequestHeader(name: string, value: Data): void {
  request_header_set(name, value);
}

/** Removes a request header (`request.headers.write`). */
export function removeRequestHeader(name: string): void {
  request_header_remove(name);
}

/**
 * Reads at most `length` bytes of the request body from `offset`, none at its
 * end (`request.body.read`).
 */
export function readRequestBody(offset: number | bigint, length: number): Bytes {
  return request_body_read(offset, length);
}

/** Reads the whole request body (`request.body.read`). */
export function requestBody(): Bytes {
  return request_body_read();
}

/** Replaces the request body (`request.body.write`). */
export function replaceRequestBody(body: Data): void {
  request_body_replace(body);
}

/**
 * Returns one field of the matched Consumer, `undefined` without one
 * (`consumer.read`).
 */
export function consumerInfo(field: ConsumerInfoField): string | undefined {
  return consumer_info(field);
}

/**
 * Returns the response header `name`, `undefined` when the response has none
 * (`response.headers.read`). Bytes that are not UTF-8 read as U+FFFD: see
 * {@link responseHeaderBytes}.
 */
export function responseHeader(name: string): string | undefined {
  return response_header_get(name, false);
}

/** Returns the response header `name` as received (`response.headers.read`). */
export function responseHeaderBytes(name: string): Bytes | undefined {
  return response_header_get(name, true);
}

/** Sets a response header (`response.headers.write`). */
export function setResponseHeader(name: string, value: Data): void {
  response_header_set(name, value);
}

/**
 * Reads at most `length` bytes of the response body from `offset`, none at its
 * end (`response.body.read`).
 */
export function readResponseBody(offset: number | bigint, length: number): Bytes {
  return response_body_read(offset, length);
}

/** Reads the whole response body (`response.body.read`). */
export function responseBody(): Bytes {
  return response_body_read();
}

/** Replaces the response body (`response.body.write`). */
export function replaceResponseBody(body: Data): void {
  response_body_replace(body);
}

/**
 * Sets the response the Phase answers with when it returns {@link RESPOND}: a
 * status from 200 to 599 and its body (`response.send`).
 */
export function sendResponse(status: number, body: Data = ""): void {
  response_send(status, body);
}

/** A chunk of a stream. */
export interface Chunk {
  readonly data: Bytes;
  readonly direction: Direction;
}

/** Reads the rest of the `onChunk` call's chunk (`stream.read`). */
export function readChunk(): Chunk {
  return chunk_read();
}

/** Replaces the chunk forwarded (`stream.write`). */
export function replaceChunk(chunk: Data): void {
  chunk_replace(chunk);
}

/**
 * Returns the per-request context value of `key`, `undefined` when unset
 * (`context.use`).
 */
export function contextGet(key: string): string | undefined {
  return context_get(key, false);
}

/** Returns the per-request context value of `key` as it was set (`context.use`). */
export function contextGetBytes(key: string): Bytes | undefined {
  return context_get(key, true);
}

/** Sets the per-request context value of `key` (`context.use`). */
export function contextSet(key: string, value: Data): void {
  context_set(key, value);
}

/**
 * Returns the State Store value of `key`, the decimal text an increment left;
 * `undefined` when unset (`state.read`).
 */
export function stateGet(key: string): string | undefined {
  return state_get(key);
}

/**
 * Adds `delta` to the State Store integer of `key`, giving a key without an
 * expiry `ttlMillis`, and returns the new value (`state.write`). In `onLog`
 * the write waits for no answer and the result is 0.
 */
export function stateIncr(key: string, delta: number | bigint, ttlMillis: number | bigint): bigint {
  return state_incr(key, delta, ttlMillis);
}

/** Adds `value` to the guest event counter `name` (`metrics.write`). */
export function metricAdd(name: string, value: number | bigint): void {
  metric_add(name, value);
}

/** Returns the digest of `input` (`crypto.use`). */
export function digest(alg: Alg, input: Data): Bytes {
  return crypto_digest(alg, input);
}

/** Returns the HMAC of `input` under `key` (`crypto.use`). */
export function hmac(alg: Alg, key: Data, input: Data): Bytes {
  return crypto_hmac(alg, key, input);
}

/**
 * A host-held key, by the handle `configure` received in place of an
 * `x-ruralz-key` field: the Plugin signs, verifies and computes HMACs with it
 * while its bytes stay in the host.
 */
export class Key {
  /** The handle. */
  readonly handle: number;

  constructor(handle: number) {
    this.handle = handle;
  }

  /** Returns the JWS-form signature of `input` by the key (`crypto.use`). */
  sign(input: Data): Bytes {
    return crypto_key_sign(this.handle, input);
  }

  /** Reports whether `signature` is the key's JWS-form signature of `input` (`crypto.use`). */
  verify(input: Data, signature: Data): boolean {
    return crypto_key_verify(this.handle, input, signature);
  }

  /** Returns the HMAC of `input` under the key (`crypto.use`). */
  hmac(input: Data): Bytes {
    return crypto_key_hmac(this.handle, input);
  }
}

/** Returns the UTF-8 of `text`, a lone surrogate as U+FFFD. */
export function encodeText(text: string): Bytes {
  return text_encode(text);
}

/** Returns the text whose UTF-8 is `bytes`, what is not UTF-8 as U+FFFD. */
export function decodeText(bytes: Uint8Array): string {
  return text_decode(bytes);
}

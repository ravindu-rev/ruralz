// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// The modules the engine gives every script (engine/src/host.rs): each Host
// Function under its name in the ABI, and `ruralz:engine`. Where `bytes` is a
// parameter, `true` asks for a `Uint8Array` instead of text.

declare module "ruralz:engine" {
  export const HostError: abstract new (...args: never) => Error & {
    readonly code: number;
    readonly hostFunction: string;
  };
  export function text_encode(text: string): Uint8Array<ArrayBuffer>;
  export function text_decode(bytes: string | Uint8Array): string;
}

declare module "ruralz:log" {
  export function log(level: number, message: string): void;
}

declare module "ruralz:clock_now" {
  export function clock_now(): bigint;
}

declare module "ruralz:random_bytes" {
  export function random_bytes(length: number): Uint8Array<ArrayBuffer>;
}

declare module "ruralz:request_info" {
  export function request_info(field: number): string;
}

declare module "ruralz:request_header_get" {
  export function request_header_get(name: string, bytes: false): string | undefined;
  export function request_header_get(
    name: string,
    bytes: true,
  ): Uint8Array<ArrayBuffer> | undefined;
}

declare module "ruralz:request_headers_list" {
  export function request_headers_list(bytes: false): { name: string; value: string }[];
  export function request_headers_list(
    bytes: true,
  ): { name: string; value: Uint8Array<ArrayBuffer> }[];
}

declare module "ruralz:request_header_set" {
  export function request_header_set(name: string, value: string | Uint8Array): void;
}

declare module "ruralz:request_header_remove" {
  export function request_header_remove(name: string): void;
}

declare module "ruralz:request_body_read" {
  export function request_body_read(
    offset?: number | bigint,
    length?: number,
  ): Uint8Array<ArrayBuffer>;
}

declare module "ruralz:request_body_replace" {
  export function request_body_replace(body: string | Uint8Array): void;
}

declare module "ruralz:consumer_info" {
  export function consumer_info(field: number): string | undefined;
}

declare module "ruralz:response_header_get" {
  export function response_header_get(name: string, bytes: false): string | undefined;
  export function response_header_get(
    name: string,
    bytes: true,
  ): Uint8Array<ArrayBuffer> | undefined;
}

declare module "ruralz:response_header_set" {
  export function response_header_set(name: string, value: string | Uint8Array): void;
}

declare module "ruralz:response_body_read" {
  export function response_body_read(
    offset?: number | bigint,
    length?: number,
  ): Uint8Array<ArrayBuffer>;
}

declare module "ruralz:response_body_replace" {
  export function response_body_replace(body: string | Uint8Array): void;
}

declare module "ruralz:response_send" {
  export function response_send(status: number, body: string | Uint8Array): void;
}

declare module "ruralz:chunk_read" {
  export function chunk_read(): { data: Uint8Array<ArrayBuffer>; direction: 0 | 1 };
}

declare module "ruralz:chunk_replace" {
  export function chunk_replace(chunk: string | Uint8Array): void;
}

declare module "ruralz:context_get" {
  export function context_get(key: string, bytes: false): string | undefined;
  export function context_get(key: string, bytes: true): Uint8Array<ArrayBuffer> | undefined;
}

declare module "ruralz:context_set" {
  export function context_set(key: string, value: string | Uint8Array): void;
}

declare module "ruralz:state_get" {
  export function state_get(key: string): string | undefined;
}

declare module "ruralz:state_incr" {
  export function state_incr(
    key: string,
    delta: number | bigint,
    ttlMillis: number | bigint,
  ): bigint;
}

declare module "ruralz:metric_add" {
  export function metric_add(name: string, value: number | bigint): void;
}

declare module "ruralz:crypto_digest" {
  export function crypto_digest(alg: number, input: string | Uint8Array): Uint8Array<ArrayBuffer>;
}

declare module "ruralz:crypto_hmac" {
  export function crypto_hmac(
    alg: number,
    key: string | Uint8Array,
    input: string | Uint8Array,
  ): Uint8Array<ArrayBuffer>;
}

declare module "ruralz:crypto_key_sign" {
  export function crypto_key_sign(key: number, input: string | Uint8Array): Uint8Array<ArrayBuffer>;
}

declare module "ruralz:crypto_key_verify" {
  export function crypto_key_verify(
    key: number,
    input: string | Uint8Array,
    signature: string | Uint8Array,
  ): boolean;
}

declare module "ruralz:crypto_key_hmac" {
  export function crypto_key_hmac(key: number, input: string | Uint8Array): Uint8Array<ArrayBuffer>;
}

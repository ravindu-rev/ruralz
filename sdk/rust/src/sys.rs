// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The Host Functions of the `ruralz.plugin.v1` import module
//! (docs/architecture/05-wasm-plugin-system.md "Host Function table"). A
//! guest imports only those it calls, as the linker drops the others, so
//! the Capabilities the host derives from its imports are the ones its code
//! uses. Off `wasm32` there is no host: every function answers
//! `ERR_ABSENT`, so the crate builds and tests on the host.

#[cfg(target_arch = "wasm32")]
#[link(wasm_import_module = "ruralz.plugin.v1")]
unsafe extern "C" {
    pub fn log(level: i32, p: u32, l: u32) -> i32;
    pub fn clock_now(out: u32) -> i32;
    pub fn random_bytes(o: u32, c: u32) -> i32;
    pub fn request_info(field: i32, o: u32, c: u32) -> i32;
    pub fn request_header_get(np: u32, nl: u32, o: u32, c: u32) -> i32;
    pub fn request_headers_list(o: u32, c: u32) -> i32;
    pub fn request_header_set(np: u32, nl: u32, vp: u32, vl: u32) -> i32;
    pub fn request_header_remove(np: u32, nl: u32) -> i32;
    pub fn request_body_read(offset: i64, o: u32, c: u32) -> i32;
    pub fn request_body_replace(p: u32, l: u32) -> i32;
    pub fn consumer_info(field: i32, o: u32, c: u32) -> i32;
    pub fn response_header_get(np: u32, nl: u32, o: u32, c: u32) -> i32;
    pub fn response_header_set(np: u32, nl: u32, vp: u32, vl: u32) -> i32;
    pub fn response_body_read(offset: i64, o: u32, c: u32) -> i32;
    pub fn response_body_replace(p: u32, l: u32) -> i32;
    pub fn response_send(status: i32, p: u32, l: u32) -> i32;
    pub fn chunk_read(o: u32, c: u32, out: u32) -> i32;
    pub fn chunk_replace(p: u32, l: u32) -> i32;
    pub fn context_get(kp: u32, kl: u32, o: u32, c: u32) -> i32;
    pub fn context_set(kp: u32, kl: u32, vp: u32, vl: u32) -> i32;
    pub fn state_get(kp: u32, kl: u32, o: u32, c: u32) -> i32;
    pub fn state_incr(kp: u32, kl: u32, delta: i64, ttl_millis: i64, out: u32) -> i32;
    pub fn metric_add(np: u32, nl: u32, value: i64) -> i32;
    pub fn crypto_digest(alg: i32, ip: u32, il: u32, o: u32, c: u32) -> i32;
    pub fn crypto_hmac(alg: i32, kp: u32, kl: u32, ip: u32, il: u32, o: u32, c: u32) -> i32;
    pub fn crypto_key_sign(key: i32, ip: u32, il: u32, o: u32, c: u32) -> i32;
    pub fn crypto_key_verify(key: i32, ip: u32, il: u32, sp: u32, sl: u32) -> i32;
    pub fn crypto_key_hmac(key: i32, ip: u32, il: u32, o: u32, c: u32) -> i32;
}

#[cfg(not(target_arch = "wasm32"))]
mod none {
    const NO_HOST: i32 = -1;

    pub unsafe fn log(_: i32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn clock_now(_: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn random_bytes(_: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn request_info(_: i32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn request_header_get(_: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn request_headers_list(_: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn request_header_set(_: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn request_header_remove(_: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn request_body_read(_: i64, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn request_body_replace(_: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn consumer_info(_: i32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn response_header_get(_: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn response_header_set(_: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn response_body_read(_: i64, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn response_body_replace(_: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn response_send(_: i32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn chunk_read(_: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn chunk_replace(_: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn context_get(_: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn context_set(_: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn state_get(_: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn state_incr(_: u32, _: u32, _: i64, _: i64, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn metric_add(_: u32, _: u32, _: i64) -> i32 {
        NO_HOST
    }

    pub unsafe fn crypto_digest(_: i32, _: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn crypto_hmac(_: i32, _: u32, _: u32, _: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn crypto_key_sign(_: i32, _: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn crypto_key_verify(_: i32, _: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }

    pub unsafe fn crypto_key_hmac(_: i32, _: u32, _: u32, _: u32, _: u32) -> i32 {
        NO_HOST
    }
}

#[cfg(not(target_arch = "wasm32"))]
pub use none::*;

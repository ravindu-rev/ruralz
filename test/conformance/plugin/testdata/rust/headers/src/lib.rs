// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The Rust PDK's guest with only `request.headers.read`: it answers
//! CONTINUE when the authorization header is hidden from both header
//! reads, CANNOT_DECIDE when it can read it (test/conformance/plugin).

#![no_std]

extern crate alloc;

use ruralz_pdk::{CANNOT_DECIDE, CONTINUE};

#[global_allocator]
static ALLOCATOR: ruralz_pdk::allocator::Allocator = ruralz_pdk::allocator::Allocator::new();

ruralz_pdk::plugin!();

#[unsafe(no_mangle)]
pub extern "C" fn rz_on_request_headers() -> i32 {
    if ruralz_pdk::request_header("authorization").is_ok() {
        return CANNOT_DECIDE;
    }
    match ruralz_pdk::request_headers() {
        Ok(hs) if hs.iter().all(|h| h.name != "authorization") => CONTINUE,
        _ => CANNOT_DECIDE,
    }
}

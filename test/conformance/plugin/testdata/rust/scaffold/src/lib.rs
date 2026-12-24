// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The Rust PDK's scaffold guest: the Plugin a new project starts from,
//! which needs no WASI and no Capability (test/conformance/plugin).

#![no_std]

extern crate alloc;

use ruralz_pdk::CONTINUE;

#[global_allocator]
static ALLOCATOR: ruralz_pdk::allocator::Allocator = ruralz_pdk::allocator::Allocator::new();

ruralz_pdk::plugin!();

#[unsafe(no_mangle)]
pub extern "C" fn rz_on_request_headers() -> i32 {
    CONTINUE
}

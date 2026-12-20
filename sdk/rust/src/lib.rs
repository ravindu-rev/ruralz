// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The Rust plugin development kit of Plugin ABI v1, `ruralz.plugin.v1`
//! (docs/architecture/05-wasm-plugin-system.md "SDK matrix"): `no_std`
//! with `alloc` and no dependencies, so it builds for every `wasm32`
//! target, `wasm32-unknown-unknown` and `wasm32v1-none` included, and a
//! guest needs no WASI.
//!
//! A guest is a `cdylib` that invokes [`plugin!`] once, which exports the
//! four functions the ABI requires (`rz_abi_version`, `rz_alloc`,
//! `rz_free` and `rz_configure`, the last calling the guest's config
//! handler), and exports one function per Phase it implements, named `rz_`
//! and the Phase in snake case, returning [`CONTINUE`], [`RESPOND`],
//! [`END_STREAM`] or [`CANNOT_DECIDE`]:
//!
//! ```ignore
//! ruralz_pdk::plugin!();
//!
//! #[unsafe(no_mangle)]
//! pub extern "C" fn rz_on_request_headers() -> i32 {
//!     match ruralz_pdk::request_header("x-country") {
//!         Ok(v) if v == b"AQ" => {
//!             let _ = ruralz_pdk::send_response(403, b"denied");
//!             ruralz_pdk::RESPOND
//!         }
//!         _ => ruralz_pdk::CONTINUE,
//!     }
//! }
//! ```
//!
//! Every Host Function has a typed wrapper here, returning the ABI's
//! [`Error`] for its negative results; after a sticky one (see [`sticky`])
//! the host fails the Phase call whatever the guest returns. Buffers the
//! crate fills with host data for its own use are zeroed before they are
//! freed, and so is every `rz_alloc` buffer at `rz_free`, which held the
//! config and its secrets. Without `std`, the `allocator` feature provides
//! a global allocator and `panic-handler` a panic handler that traps.

#![no_std]
#![warn(missing_docs)]

extern crate alloc;

#[cfg(test)]
extern crate std;

#[allow(missing_docs)]
pub mod abi;
#[cfg(any(all(feature = "allocator", target_arch = "wasm32"), test))]
pub mod allocator;
mod buffer;
mod error;
mod exports;
mod headers;
mod host;
mod sys;

pub use error::{Error, sticky};
pub use exports::{__accept_config, __rz_alloc, __rz_configure, __rz_free};
pub use headers::Header;
pub use host::*;

/// Passes the request on.
pub const CONTINUE: i32 = 0;
/// Answers with the response an accepted [`send_response`] set.
pub const RESPOND: i32 = 1;
/// Ends the stream after this chunk, in `onChunk`.
pub const END_STREAM: i32 = 2;
/// Applies the Policy's `failureMode`.
pub const CANNOT_DECIDE: i32 = -1;

#[cfg(all(feature = "panic-handler", target_arch = "wasm32", not(test)))]
#[panic_handler]
fn panic(_: &core::panic::PanicInfo<'_>) -> ! {
    core::arch::wasm32::unreachable()
}

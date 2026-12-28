// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The JavaScript engine of the TypeScript PDK
//! (docs/architecture/05-wasm-plugin-system.md "SDK matrix"): QuickJS-ng
//! behind the exports of Plugin ABI v1, for `wasm32-unknown-unknown`, so it
//! imports nothing but the Host Functions. `ruralz plugin build` adds the
//! bundled script of a project and stubs every Host Function the Plugin
//! declares no Capability for.
//!
//! `_initialize` evaluates the script as an ES module that may import the
//! modules of `src/host.rs`, among them each Host Function as a JavaScript
//! function. Its export `configure` receives the Policy's config, and an
//! export named as a Phase runs in that Phase.

mod heap;
mod host;
mod local;
mod plugin;
mod script;
mod value;

/// Evaluates the script of the Plugin.
#[unsafe(no_mangle)]
pub extern "C" fn _initialize() {
    plugin::initialize();
}

/// The major version of the Plugin ABI.
#[unsafe(no_mangle)]
pub extern "C" fn rz_abi_version() -> i32 {
    1
}

/// A new buffer for `n` bytes of host data, 0 when memory runs out.
#[unsafe(no_mangle)]
pub extern "C" fn rz_alloc(n: i32) -> i32 {
    ruralz_pdk::__rz_alloc(n)
}

/// Zeroes and frees the `rz_alloc` buffer at `p`.
#[unsafe(no_mangle)]
pub extern "C" fn rz_free(p: i32) {
    ruralz_pdk::__rz_free(p);
}

/// Passes the `n` bytes of config at `p` to the script; 0 accepts them.
#[unsafe(no_mangle)]
pub extern "C" fn rz_configure(p: i32, n: i32) -> i32 {
    ruralz_pdk::__rz_configure(p, n, plugin::configure)
}

/// Defines the Phases: the export the host calls and the export of the
/// script that serves it.
macro_rules! phases {
    ($($export:ident $name:literal,)*) => {
        /// The Phases, by the name of the script's export.
        const PHASES: &[&std::ffi::CStr] = &[$($name),*];

        /// The Phases, as indexes of [`PHASES`].
        #[allow(non_camel_case_types)]
        enum Phase { $($export),* }

        $(
            /// Runs the script's handler of the Phase.
            #[unsafe(no_mangle)]
            pub extern "C" fn $export() -> i32 {
                plugin::phase(Phase::$export as usize)
            }
        )*
    };
}

phases! {
    rz_on_request_headers c"onRequestHeaders",
    rz_on_request_body c"onRequestBody",
    rz_on_route c"onRoute",
    rz_on_upstream_request c"onUpstreamRequest",
    rz_on_upstream_response_headers c"onUpstreamResponseHeaders",
    rz_on_upstream_response_body c"onUpstreamResponseBody",
    rz_on_response c"onResponse",
    rz_on_log c"onLog",
    rz_on_chunk c"onChunk",
}

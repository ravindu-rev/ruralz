// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The four exports the ABI requires, which [`plugin!`] defines in the
//! guest crate.
//!
//! [`plugin!`]: crate::plugin

use alloc::alloc::{Layout, alloc_zeroed, dealloc};

use crate::buffer::zero;

/// The bytes before every `rz_alloc` buffer that hold its length.
const HEADER: usize = 4;

/// The layout of an `rz_alloc` buffer of `n` bytes with its length header.
fn layout(n: usize) -> Option<Layout> {
    Layout::from_size_align(n.checked_add(HEADER)?, HEADER).ok()
}

/// `rz_alloc`: a new buffer of `n` bytes, which the guest keeps until
/// `rz_free`; 0 when `n` is negative or memory runs out.
#[doc(hidden)]
pub fn __rz_alloc(n: i32) -> i32 {
    let Ok(n) = usize::try_from(n) else { return 0 };
    let Some(l) = layout(n) else { return 0 };
    let base = unsafe { alloc_zeroed(l) };
    if base.is_null() {
        return 0;
    }
    unsafe {
        base.cast::<u32>().write(n as u32);
        base.add(HEADER) as usize as i32
    }
}

/// `rz_free`: zeroes and frees the `rz_alloc` buffer at `p`, which held
/// host data such as the config and its secrets.
#[doc(hidden)]
pub fn __rz_free(p: i32) {
    if p == 0 {
        return;
    }
    unsafe {
        let base = (p as usize as *mut u8).sub(HEADER);
        let n = base.cast::<u32>().read() as usize;
        zero(core::slice::from_raw_parts_mut(base.add(HEADER), n));
        if let Some(l) = layout(n) {
            dealloc(base, l);
        }
    }
}

/// `rz_configure`: passes the `n` config bytes of the `rz_alloc` buffer at
/// `p` to `handler`; 0 when it accepts them, 1 when it refuses them.
#[doc(hidden)]
pub fn __rz_configure(p: i32, n: i32, handler: fn(&[u8]) -> bool) -> i32 {
    let Ok(n) = usize::try_from(n) else { return 1 };
    let config: &[u8] = if n == 0 {
        &[]
    } else {
        unsafe { core::slice::from_raw_parts(p as usize as *const u8, n) }
    };
    if handler(config) { 0 } else { 1 }
}

/// A config handler that accepts every config.
#[doc(hidden)]
pub fn __accept_config(_: &[u8]) -> bool {
    true
}

/// Exports the four functions Plugin ABI v1 requires from the guest crate:
/// `rz_abi_version`, `rz_alloc`, `rz_free` and `rz_configure`, which
/// passes the Policy's config, canonical JSON with each `x-ruralz-secret`
/// field's value and each `x-ruralz-key` field's [`Key`] handle in place of
/// its reference, to `configure = handler`, a `fn(&[u8]) -> bool` that
/// returns false to refuse it, failing the activation. Without a handler
/// every config is accepted. Invoke it once, at the crate root.
///
/// [`Key`]: crate::Key
#[macro_export]
macro_rules! plugin {
    () => {
        $crate::plugin!(configure = $crate::__accept_config);
    };
    (configure = $handler:path) => {
        #[unsafe(no_mangle)]
        pub extern "C" fn rz_abi_version() -> i32 {
            1
        }

        #[unsafe(no_mangle)]
        pub extern "C" fn rz_alloc(n: i32) -> i32 {
            $crate::__rz_alloc(n)
        }

        #[unsafe(no_mangle)]
        pub extern "C" fn rz_free(p: i32) {
            $crate::__rz_free(p)
        }

        #[unsafe(no_mangle)]
        pub extern "C" fn rz_configure(p: i32, n: i32) -> i32 {
            $crate::__rz_configure(p, n, $handler)
        }
    };
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn configure_runs_the_handler() {
        let cfg = b"{\"a\":1}";
        assert_eq!(__rz_configure(0, 0, |c| c.is_empty()), 0);
        // Addresses only round-trip where they fit an i32; the handler logic
        // is what this checks off wasm32.
        assert_eq!(__rz_configure(0, -1, |_| true), 1);
        let _ = cfg;
    }
}

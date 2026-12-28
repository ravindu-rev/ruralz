// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The script of the Plugin, which `ruralz plugin build` adds to the module.

use std::{ptr, slice};

/// Where a script lies in memory, followed by a NUL byte.
#[repr(C)]
pub struct Place {
    addr: u32,
    len: u32,
}

/// The script's place, all zero in the engine as it is built:
/// `ruralz plugin build` finds this symbol by its export, writes the script
/// and its NUL into memory of their own, and the address and length here,
/// each little-endian.
#[unsafe(export_name = "rz_script")]
pub static SCRIPT: Place = Place { addr: 0, len: 0 };

/// Returns the script and its NUL byte; None in an engine without one.
pub fn read() -> Option<&'static [u8]> {
    // Volatile, as the module that runs holds other bytes there than the one
    // the compiler sees.
    let p = unsafe { ptr::read_volatile(&raw const SCRIPT) };
    if p.addr == 0 {
        return None;
    }
    Some(unsafe { slice::from_raw_parts(p.addr as usize as *const u8, p.len as usize + 1) })
}

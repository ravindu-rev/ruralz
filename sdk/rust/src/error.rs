// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The ABI's errors.

use crate::abi::Err;

/// A Host Function's negative result: the ABI's [`Err`].
pub type Error = Err;

/// Reports whether `e` ends the Phase call: after `Phase`, `Budget` or
/// `Denied` the host fails it with RZ-PLG-006 whatever the guest returns.
pub fn sticky(e: Error) -> bool {
    matches!(e, Err::Phase | Err::Budget | Err::Denied)
}

/// Returns the result of a Host Function call: `Ok` with a non-negative
/// value, else its error; a negative number the ABI does not define reads
/// as `Unspecified`.
pub(crate) fn check(r: i32) -> Result<u32, Error> {
    if r >= 0 {
        return Ok(r as u32);
    }
    Err(Err::from_i32(r).unwrap_or(Err::Unspecified))
}

impl core::fmt::Display for Err {
    fn fmt(&self, f: &mut core::fmt::Formatter<'_>) -> core::fmt::Result {
        f.write_str(match self {
            Err::Unspecified => "ruralz: unknown error",
            Err::Absent => "ruralz: absent",
            Err::Phase => "ruralz: not valid in this Phase",
            Err::Budget => "ruralz: budget exhausted",
            Err::Limit => "ruralz: limit reached",
            Err::Unavailable => "ruralz: unavailable",
            Err::Invalid => "ruralz: invalid argument",
            Err::Denied => "ruralz: Capability not granted",
        })
    }
}

impl core::error::Error for Err {}

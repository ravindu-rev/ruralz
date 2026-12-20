// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! An example Plugin built with the Rust PDK: in `onRequestBody` it
//! verifies the request's HMAC-SHA256 signature with a host-held key, so
//! the key never enters guest memory. A client sends
//! `x-signature-timestamp`, the Unix time in seconds, and `x-signature`,
//! the hexadecimal HMAC-SHA256 of `<timestamp>.<body>`. A missing, stale
//! or wrong signature gets 401. Its config is `{"key": <x-ruralz-key HS256
//! field with operation hmac>, "toleranceSeconds": <1 to 3600, default
//! 300>}`; it needs `request.headers.read`, `request.body.read`,
//! `crypto.use`, `clock.read` and `response.send`.

#![no_std]

extern crate alloc;

use alloc::vec::Vec;
use core::cell::Cell;

use ruralz_pdk::{CANNOT_DECIDE, CONTINUE, Key, RESPOND};

#[global_allocator]
static ALLOCATOR: ruralz_pdk::allocator::Allocator = ruralz_pdk::allocator::Allocator::new();

ruralz_pdk::plugin!(configure = configure);

/// toleranceSeconds when the config has none.
const DEFAULT_TOLERANCE: i64 = 300;

/// The configured key handle and tolerance: an instance serves one call at
/// a time, and `rz_configure` runs before any Phase.
struct Config {
    key: Cell<i32>,
    tolerance: Cell<i64>,
}

// SAFETY: a Wasm guest instance runs on one thread.
unsafe impl Sync for Config {}

static CONFIG: Config = Config {
    key: Cell::new(0),
    tolerance: Cell::new(DEFAULT_TOLERANCE),
};

/// Takes the Policy's config; false refuses it.
fn configure(config: &[u8]) -> bool {
    let Some(members) = json::members(config) else {
        return false;
    };
    let (mut key, mut tolerance) = (0, DEFAULT_TOLERANCE);
    for (name, value) in members {
        match name.as_str() {
            "key" => match i32::try_from(value) {
                Ok(handle) if handle > 0 => key = handle,
                _ => return false,
            },
            "toleranceSeconds" => tolerance = value,
            _ => return false,
        }
    }
    if key == 0 {
        return false;
    }
    CONFIG.key.set(key);
    CONFIG.tolerance.set(tolerance);
    true
}

/// Answers 401 unless the signature verifies.
#[unsafe(no_mangle)]
pub extern "C" fn rz_on_request_body() -> i32 {
    if verified().is_some() {
        return CONTINUE;
    }
    match ruralz_pdk::send_response(401, b"invalid request signature\n") {
        Ok(()) => RESPOND,
        Err(_) => CANNOT_DECIDE,
    }
}

/// Some when the timestamp is fresh and the signature matches.
fn verified() -> Option<()> {
    let ts = ruralz_pdk::request_header("x-signature-timestamp").ok()?;
    let sent = ruralz_pdk::request_header("x-signature").ok()?;
    let at: i64 = core::str::from_utf8(&ts).ok()?.parse().ok()?;
    let now = ruralz_pdk::clock_now().ok()? / 1_000_000_000;
    if (now - at).abs() > CONFIG.tolerance.get() {
        return None;
    }
    let sig = hex(&sent)?;
    let mut signed = ts;
    signed.push(b'.');
    signed.extend_from_slice(&ruralz_pdk::request_body().ok()?);
    let mac = Key(CONFIG.key.get()).hmac(&signed).ok()?;
    equal(&sig, &mac).then_some(())
}

/// The bytes of a hexadecimal string, or None.
fn hex(s: &[u8]) -> Option<Vec<u8>> {
    if !s.len().is_multiple_of(2) {
        return None;
    }
    s.chunks(2)
        .map(|pair| {
            let digit = |c: u8| (c as char).to_digit(16);
            Some((digit(pair[0])? * 16 + digit(pair[1])?) as u8)
        })
        .collect()
}

/// Compares two byte strings in time that depends only on their lengths.
fn equal(a: &[u8], b: &[u8]) -> bool {
    if a.len() != b.len() {
        return false;
    }
    let diff = a.iter().zip(b).fold(0u8, |d, (x, y)| d | (x ^ y));
    core::hint::black_box(diff) == 0
}

/// A reader of the JSON object `rz_configure` receives, for the integer
/// members this Plugin's configSchema allows.
mod json {
    use alloc::string::String;
    use alloc::vec::Vec;

    /// The members of a JSON object of integer members, or None for
    /// anything else.
    pub fn members(json: &[u8]) -> Option<Vec<(String, i64)>> {
        let mut s = Scanner { b: json, i: 0 };
        let mut out = Vec::new();
        s.expect(b'{')?;
        if s.peek()? == b'}' {
            s.i += 1;
        } else {
            loop {
                let key = s.key()?;
                s.expect(b':')?;
                out.push((key, s.int()?));
                match s.next()? {
                    b',' => {}
                    b'}' => break,
                    _ => return None,
                }
            }
        }
        s.ws();
        (s.i == s.b.len()).then_some(out)
    }

    struct Scanner<'a> {
        b: &'a [u8],
        i: usize,
    }

    impl Scanner<'_> {
        fn ws(&mut self) {
            while matches!(self.b.get(self.i), Some(b' ' | b'\t' | b'\n' | b'\r')) {
                self.i += 1;
            }
        }

        fn peek(&mut self) -> Option<u8> {
            self.ws();
            self.b.get(self.i).copied()
        }

        fn next(&mut self) -> Option<u8> {
            let c = self.peek()?;
            self.i += 1;
            Some(c)
        }

        fn expect(&mut self, c: u8) -> Option<()> {
            (self.next()? == c).then_some(())
        }

        /// A member name: the configSchema's names need no escapes.
        fn key(&mut self) -> Option<String> {
            self.expect(b'"')?;
            let start = self.i;
            while self
                .b
                .get(self.i)
                .is_some_and(|&c| c != b'"' && c != b'\\' && c >= 0x20)
            {
                self.i += 1;
            }
            let name = core::str::from_utf8(&self.b[start..self.i]).ok()?;
            self.expect(b'"')?;
            Some(String::from(name))
        }

        fn int(&mut self) -> Option<i64> {
            self.ws();
            let start = self.i;
            if self.b.get(self.i) == Some(&b'-') {
                self.i += 1;
            }
            while self.b.get(self.i).is_some_and(u8::is_ascii_digit) {
                self.i += 1;
            }
            core::str::from_utf8(&self.b[start..self.i])
                .ok()?
                .parse()
                .ok()
        }
    }
}

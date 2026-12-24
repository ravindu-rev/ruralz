// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! An example Plugin built with the Rust PDK: in `onRequestHeaders` it sets
//! the request header the Policy's config names to the config's value,
//! replacing any value the client sent. Its config is
//! `{"name": <header name>, "value": <header value>}`; it needs
//! `request.headers.write` and `log.write`.

#![no_std]

extern crate alloc;

use alloc::string::String;
use core::cell::RefCell;

use ruralz_pdk::abi::Level;
use ruralz_pdk::{CANNOT_DECIDE, CONTINUE};

#[global_allocator]
static ALLOCATOR: ruralz_pdk::allocator::Allocator = ruralz_pdk::allocator::Allocator::new();

ruralz_pdk::plugin!(configure = configure);

/// The configured header name and value.
struct Header {
    name: String,
    value: String,
}

/// The guest's state: an instance serves one call at a time, and
/// `rz_configure` runs before any Phase.
struct State(RefCell<Option<Header>>);

// SAFETY: a Wasm guest instance runs on one thread.
unsafe impl Sync for State {}

static HEADER: State = State(RefCell::new(None));

/// Takes the Policy's config; false refuses it.
fn configure(config: &[u8]) -> bool {
    let Some(members) = json::members(config) else {
        return false;
    };
    let (mut name, mut value) = (None, None);
    for (key, v) in members {
        match key.as_str() {
            "name" if !v.is_empty() => name = Some(v),
            "value" => value = Some(v),
            _ => return false,
        }
    }
    let (Some(name), Some(value)) = (name, value) else {
        return false;
    };
    *HEADER.0.borrow_mut() = Some(Header { name, value });
    true
}

/// Sets the header. A name the host refuses to write, such as Host or a
/// framing header, cannot decide, so the Policy's failureMode applies.
#[unsafe(no_mangle)]
pub extern "C" fn rz_on_request_headers() -> i32 {
    let header = HEADER.0.borrow();
    let Some(h) = header.as_ref() else {
        return CANNOT_DECIDE;
    };
    match ruralz_pdk::set_request_header(&h.name, h.value.as_bytes()) {
        Ok(()) => CONTINUE,
        Err(e) => {
            let _ = ruralz_pdk::log(Level::Warn, &alloc::format!("header-rewrite: {e}"));
            CANNOT_DECIDE
        }
    }
}

/// A reader of the JSON object `rz_configure` receives, for the string
/// members this Plugin's configSchema allows.
mod json {
    use alloc::string::String;
    use alloc::vec::Vec;

    /// The members of a JSON object of string members, or None for
    /// anything else.
    pub fn members(json: &[u8]) -> Option<Vec<(String, String)>> {
        let mut s = Scanner { b: json, i: 0 };
        let mut out = Vec::new();
        s.expect(b'{')?;
        if s.peek()? == b'}' {
            s.i += 1;
        } else {
            loop {
                let key = s.string()?;
                s.expect(b':')?;
                let value = s.string()?;
                out.push((key, value));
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

        fn hex4(&mut self) -> Option<u32> {
            let digits = self.b.get(self.i..self.i + 4)?;
            self.i += 4;
            u32::from_str_radix(core::str::from_utf8(digits).ok()?, 16).ok()
        }

        fn string(&mut self) -> Option<String> {
            self.expect(b'"')?;
            let mut out = Vec::new();
            loop {
                let c = *self.b.get(self.i)?;
                self.i += 1;
                match c {
                    b'"' => return String::from_utf8(out).ok(),
                    b'\\' => {
                        let e = *self.b.get(self.i)?;
                        self.i += 1;
                        let ch = match e {
                            b'"' | b'\\' | b'/' => char::from(e),
                            b'b' => '\u{8}',
                            b'f' => '\u{c}',
                            b'n' => '\n',
                            b'r' => '\r',
                            b't' => '\t',
                            b'u' => self.unicode()?,
                            _ => return None,
                        };
                        let mut buf = [0u8; 4];
                        out.extend_from_slice(ch.encode_utf8(&mut buf).as_bytes());
                    }
                    0..0x20 => return None,
                    _ => out.push(c),
                }
            }
        }

        fn unicode(&mut self) -> Option<char> {
            let hi = self.hex4()?;
            if !(0xD800..0xDC00).contains(&hi) {
                return char::from_u32(hi);
            }
            if self.b.get(self.i..self.i + 2)? != b"\\u" {
                return None;
            }
            self.i += 2;
            let lo = self.hex4()?;
            if !(0xDC00..0xE000).contains(&lo) {
                return None;
            }
            char::from_u32(0x10000 + ((hi - 0xD800) << 10) + (lo - 0xDC00))
        }
    }
}

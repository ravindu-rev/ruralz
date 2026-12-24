// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! An example Plugin built with the Rust PDK: it counts each Consumer's
//! requests on a State Store key in a window that starts at the
//! Consumer's first request, and answers the count in `x-consumer-count`.
//! In `onRequestHeaders` it increments the key the Consumer's name gives,
//! expiring `windowSeconds` after it is created, and keeps the count in
//! the request's context; in `onResponse` it sets the header. A request
//! without a Consumer, or one the State Store cannot count, passes without
//! the header. Its config is `{"windowSeconds": <1 to 86400, default
//! 60>}`; it needs `consumer.read`, `state.write`, `context.use`,
//! `response.headers.write` and `log.write`, and an authentication Policy
//! before it.

#![no_std]

extern crate alloc;

use alloc::format;
use core::cell::Cell;

use ruralz_pdk::CONTINUE;
use ruralz_pdk::abi::{ConsumerInfoField, Level};

#[global_allocator]
static ALLOCATOR: ruralz_pdk::allocator::Allocator = ruralz_pdk::allocator::Allocator::new();

ruralz_pdk::plugin!(configure = configure);

/// windowSeconds when the config has none.
const DEFAULT_WINDOW: i64 = 60;

/// The context key holding the request's count.
const COUNT_KEY: &str = "count";

/// The configured window: an instance serves one call at a time, and
/// `rz_configure` runs before any Phase.
struct Window(Cell<i64>);

// SAFETY: a Wasm guest instance runs on one thread.
unsafe impl Sync for Window {}

static WINDOW: Window = Window(Cell::new(DEFAULT_WINDOW));

/// Takes the Policy's config; false refuses it.
fn configure(config: &[u8]) -> bool {
    let Some(members) = json::members(config) else {
        return false;
    };
    let mut window = DEFAULT_WINDOW;
    for (name, value) in members {
        match name.as_str() {
            "windowSeconds" => window = value,
            _ => return false,
        }
    }
    WINDOW.0.set(window);
    true
}

/// Counts the Consumer's request.
#[unsafe(no_mangle)]
pub extern "C" fn rz_on_request_headers() -> i32 {
    let Ok(name) = ruralz_pdk::consumer_info(ConsumerInfoField::Name) else {
        return CONTINUE;
    };
    let Ok(name) = core::str::from_utf8(&name) else {
        return CONTINUE;
    };
    let Ok(n) = ruralz_pdk::state_incr(name, 1, WINDOW.0.get() * 1000) else {
        return CONTINUE;
    };
    // A count the context cannot hold is not answered.
    let _ = ruralz_pdk::context_set(COUNT_KEY, format!("{n}").as_bytes());
    CONTINUE
}

/// Answers the count.
#[unsafe(no_mangle)]
pub extern "C" fn rz_on_response() -> i32 {
    let Ok(n) = ruralz_pdk::context_get(COUNT_KEY) else {
        return CONTINUE;
    };
    if let Err(e) = ruralz_pdk::set_response_header("x-consumer-count", &n) {
        let _ = ruralz_pdk::log(Level::Warn, &format!("consumer-counter: {e}"));
    }
    CONTINUE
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

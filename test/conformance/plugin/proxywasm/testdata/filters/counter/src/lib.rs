// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//! Counts the requests of each path in the shared data, and tells the client the count
//! in `x-count`.

use proxy_wasm::traits::{Context, HttpContext};
use proxy_wasm::types::{Action, Status};

proxy_wasm::main! {{
    proxy_wasm::set_http_context(|_, _| -> Box<dyn HttpContext> { Box::new(Counter::default()) });
}}

/// The context of a request.
#[derive(Default)]
struct Counter {
    count: u64,
}

impl Context for Counter {}

impl HttpContext for Counter {
    fn on_http_request_headers(&mut self, _count: usize, _end_of_stream: bool) -> Action {
        let path = self.get_http_request_header(":path").unwrap_or_default();
        let key = format!("count {path}");
        // Another instance can count in between, so the new value only takes the place of
        // the one it was made from.
        loop {
            let (value, cas) = self.get_shared_data(&key);
            let before = value
                .and_then(|v| v.try_into().ok())
                .map_or(0, u64::from_le_bytes);
            self.count = before + 1;
            match self.set_shared_data(&key, Some(&self.count.to_le_bytes()), cas) {
                Ok(()) => return Action::Continue,
                Err(Status::CasMismatch) => {}
                Err(status) => panic!("unexpected status: {}", status as u32),
            }
        }
    }

    fn on_http_response_headers(&mut self, _count: usize, _end_of_stream: bool) -> Action {
        self.set_http_response_header("x-count", Some(&self.count.to_string()));
        Action::Continue
    }
}

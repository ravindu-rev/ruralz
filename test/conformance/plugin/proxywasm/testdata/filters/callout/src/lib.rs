// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//! Calls another service before it lets a request with `x-call` go on, in the way that
//! the header names, and answers the request itself when the call cannot be made. To one
//! with `x-queue` it answers what it finds of the shared queue of that name.

use std::time::Duration;

use proxy_wasm::traits::{Context, HttpContext};
use proxy_wasm::types::{Action, Status};

proxy_wasm::main! {{
    proxy_wasm::set_http_context(|_, _| -> Box<dyn HttpContext> { Box::new(Callout) });
}}

/// The context of a request.
struct Callout;

impl Callout {
    /// Makes an `http` or `grpc` call, or opens a `stream`. With `cancel` it ends a call
    /// that it never made, which the SDK takes as a fault of the filter.
    fn call(&self, kind: &str) -> Result<u32, Status> {
        let timeout = Duration::from_secs(1);
        match kind {
            "grpc" => self.dispatch_grpc_call("other", "Orders", "Get", vec![], None, timeout),
            "stream" => self.open_grpc_stream("other", "Orders", "Watch", vec![]),
            "cancel" => {
                self.cancel_grpc_call(7);
                Ok(7)
            }
            _ => {
                let headers = vec![(":method", "GET"), (":path", "/"), (":authority", "other")];
                self.dispatch_http_call("other", headers, None, vec![], timeout)
            }
        }
    }

    /// Registers the shared queue `name`, and tells whether another filter has one of this
    /// name, what became of an item for the queue, and what waits in it.
    fn queue(&self, name: &str) -> String {
        let queue = self.register_shared_queue(name);
        format!(
            "found: {:?}, sent: {:?}, waiting: {:?}\n",
            self.resolve_shared_queue("", name),
            self.enqueue_shared_queue(queue, Some(b"item")),
            self.dequeue_shared_queue(queue),
        )
    }
}

impl Context for Callout {
    fn on_http_call_response(
        &mut self,
        _token: u32,
        _headers: usize,
        _body: usize,
        _trailers: usize,
    ) {
        self.resume_http_request();
    }
}

impl HttpContext for Callout {
    fn on_http_request_headers(&mut self, _count: usize, _end_of_stream: bool) -> Action {
        if let Some(name) = self.get_http_request_header("x-queue") {
            self.send_http_response(200, vec![], Some(self.queue(&name).as_bytes()));
            return Action::Pause;
        }
        let Some(kind) = self.get_http_request_header("x-call") else {
            return Action::Continue;
        };
        if let Err(status) = self.call(&kind) {
            let body = format!("no call: {status:?}\n");
            self.send_http_response(503, vec![], Some(body.as_bytes()));
        }
        Action::Pause
    }
}

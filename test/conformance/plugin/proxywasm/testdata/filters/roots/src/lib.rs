// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//! Two filters in one module, each a root context under its root ID: `refuse` answers
//! every request with 403, and `mark` sets `x-marked-by` on it. Under another root ID, or
//! without one, a request goes on as it is.

use proxy_wasm::hostcalls;
use proxy_wasm::traits::{Context, HttpContext, RootContext};
use proxy_wasm::types::{Action, ContextType};

proxy_wasm::main! {{
    proxy_wasm::set_root_context(|_| -> Box<dyn RootContext> {
        let id = hostcalls::get_property(vec!["plugin_root_id"]).unwrap().unwrap_or_default();
        match id.as_slice() {
            b"refuse" => Box::new(Refuse),
            b"mark" => Box::new(Mark),
            _ => Box::new(Other),
        }
    });
}}

/// The root context under `refuse`.
struct Refuse;

impl Context for Refuse {}

impl RootContext for Refuse {
    fn create_http_context(&self, _id: u32) -> Option<Box<dyn HttpContext>> {
        Some(Box::new(Refused))
    }

    fn get_type(&self) -> Option<ContextType> {
        Some(ContextType::HttpContext)
    }
}

/// The context of a request that is refused.
struct Refused;

impl Context for Refused {}

impl HttpContext for Refused {
    fn on_http_request_headers(&mut self, _count: usize, _end_of_stream: bool) -> Action {
        self.send_http_response(403, vec![("x-refused-by", "refuse")], Some(b"refused\n"));
        Action::Pause
    }
}

/// The root context under `mark`.
struct Mark;

impl Context for Mark {}

impl RootContext for Mark {
    fn create_http_context(&self, _id: u32) -> Option<Box<dyn HttpContext>> {
        Some(Box::new(Marked))
    }

    fn get_type(&self) -> Option<ContextType> {
        Some(ContextType::HttpContext)
    }
}

/// The context of a request that is marked.
struct Marked;

impl Context for Marked {}

impl HttpContext for Marked {
    fn on_http_request_headers(&mut self, _count: usize, _end_of_stream: bool) -> Action {
        self.set_http_request_header("x-marked-by", Some("mark"));
        Action::Continue
    }
}

/// The root context under any other root ID, whose requests go on as they are.
struct Other;

impl Context for Other {}

impl RootContext for Other {
    fn create_http_context(&self, _id: u32) -> Option<Box<dyn HttpContext>> {
        Some(Box::new(Untouched))
    }

    fn get_type(&self) -> Option<ContextType> {
        Some(ContextType::HttpContext)
    }
}

/// The context of a request that goes on as it is.
struct Untouched;

impl Context for Untouched {}

impl HttpContext for Untouched {}

// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//! Sets the header that its configuration names, the text `<name>: <value>`, on the
//! request and on the response, and takes `x-internal` off both.

use log::error;
use proxy_wasm::traits::{Context, HttpContext, RootContext};
use proxy_wasm::types::{Action, ContextType, LogLevel};

proxy_wasm::main! {{
    proxy_wasm::set_log_level(LogLevel::Info);
    proxy_wasm::set_root_context(|_| -> Box<dyn RootContext> { Box::new(Root::default()) });
}}

#[derive(Clone, Default)]
struct Root {
    name: String,
    value: String,
}

impl Context for Root {}

impl RootContext for Root {
    fn on_configure(&mut self, _size: usize) -> bool {
        let text = self.get_plugin_configuration().unwrap_or_default();
        let text = String::from_utf8_lossy(&text);
        let Some((name, value)) = text.split_once(": ") else {
            error!("the configuration {text:?} names no header");
            return false;
        };
        (self.name, self.value) = (name.to_string(), value.to_string());
        true
    }

    fn create_http_context(&self, _id: u32) -> Option<Box<dyn HttpContext>> {
        Some(Box::new(Headers(self.clone())))
    }

    fn get_type(&self) -> Option<ContextType> {
        Some(ContextType::HttpContext)
    }
}

/// The context of a request.
struct Headers(Root);

impl Context for Headers {}

impl HttpContext for Headers {
    fn on_http_request_headers(&mut self, _count: usize, _end_of_stream: bool) -> Action {
        self.set_http_request_header(&self.0.name, Some(&self.0.value));
        self.set_http_request_header("x-internal", None);
        Action::Continue
    }

    fn on_http_response_headers(&mut self, _count: usize, _end_of_stream: bool) -> Action {
        self.add_http_response_header(&self.0.name, &self.0.value);
        self.remove_http_response_header("x-internal");
        Action::Continue
    }
}

// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//! Reads the body of a request while it holds the headers back: a body with the word
//! that its configuration names is answered with 403, and of any other the Upstream
//! gets the size in `x-body-size`. The body of a response loses the word.

use proxy_wasm::traits::{Context, HttpContext, RootContext};
use proxy_wasm::types::{Action, Bytes, ContextType};

proxy_wasm::main! {{
    proxy_wasm::set_root_context(|_| -> Box<dyn RootContext> { Box::new(Root::default()) });
}}

#[derive(Default)]
struct Root {
    word: Bytes,
}

impl Context for Root {}

impl RootContext for Root {
    fn on_configure(&mut self, _size: usize) -> bool {
        self.word = self.get_plugin_configuration().unwrap_or_default();
        !self.word.is_empty()
    }

    fn create_http_context(&self, _id: u32) -> Option<Box<dyn HttpContext>> {
        Some(Box::new(Body {
            word: self.word.clone(),
        }))
    }

    fn get_type(&self) -> Option<ContextType> {
        Some(ContextType::HttpContext)
    }
}

/// The context of a request.
struct Body {
    word: Bytes,
}

impl Body {
    /// Where the word begins in text, if it is there.
    fn find(&self, text: &[u8]) -> Option<usize> {
        text.windows(self.word.len())
            .position(|w| w == self.word.as_slice())
    }
}

impl Context for Body {}

impl HttpContext for Body {
    fn on_http_request_headers(&mut self, _count: usize, end_of_stream: bool) -> Action {
        if end_of_stream {
            return Action::Continue;
        }
        Action::Pause
    }

    fn on_http_request_body(&mut self, size: usize, end_of_stream: bool) -> Action {
        if !end_of_stream {
            return Action::Pause;
        }
        let body = self.get_http_request_body(0, size).unwrap_or_default();
        if self.find(&body).is_some() {
            self.send_http_response(
                403,
                vec![("x-refused-by", "body")],
                Some(b"the body is refused\n"),
            );
            return Action::Pause;
        }
        self.set_http_request_header("x-body-size", Some(&body.len().to_string()));
        Action::Continue
    }

    fn on_http_response_headers(&mut self, _count: usize, _end_of_stream: bool) -> Action {
        self.set_http_response_header("content-length", None);
        Action::Continue
    }

    fn on_http_response_body(&mut self, size: usize, end_of_stream: bool) -> Action {
        if !end_of_stream {
            return Action::Pause;
        }
        let mut body = self.get_http_response_body(0, size).unwrap_or_default();
        while let Some(at) = self.find(&body) {
            body.drain(at..at + self.word.len());
        }
        self.set_http_response_body(0, size, &body);
        Action::Continue
    }
}

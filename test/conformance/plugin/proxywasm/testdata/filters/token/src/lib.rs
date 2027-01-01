// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//! Refuses a request without the bearer token that the member `token` of its
//! configuration holds: a gRPC call with the status UNAUTHENTICATED, any other request
//! with 401. A request with the token goes on without it.

use proxy_wasm::traits::{Context, HttpContext, RootContext};
use proxy_wasm::types::{Action, ContextType, GrpcStatusCode};

proxy_wasm::main! {{
    proxy_wasm::set_root_context(|_| -> Box<dyn RootContext> { Box::new(Root::default()) });
}}

#[derive(Default)]
struct Root {
    want: String,
}

impl Context for Root {}

impl RootContext for Root {
    fn on_configure(&mut self, _size: usize) -> bool {
        let text = self.get_plugin_configuration().unwrap_or_default();
        let text = String::from_utf8_lossy(&text);
        let Some(token) = text
            .strip_prefix(r#"{"token":""#)
            .and_then(|t| t.strip_suffix(r#""}"#))
        else {
            return false;
        };
        self.want = format!("Bearer {token}");
        true
    }

    fn create_http_context(&self, _id: u32) -> Option<Box<dyn HttpContext>> {
        Some(Box::new(Token {
            want: self.want.clone(),
        }))
    }

    fn get_type(&self) -> Option<ContextType> {
        Some(ContextType::HttpContext)
    }
}

/// The context of a request.
struct Token {
    want: String,
}

impl Context for Token {}

impl HttpContext for Token {
    fn on_http_request_headers(&mut self, _count: usize, _end_of_stream: bool) -> Action {
        if self.get_http_request_header("authorization").as_ref() == Some(&self.want) {
            self.set_http_request_header("authorization", None);
            return Action::Continue;
        }
        let grpc = self
            .get_http_request_header("content-type")
            .is_some_and(|t| t.starts_with("application/grpc"));
        if grpc {
            self.send_grpc_response(
                GrpcStatusCode::Unauthenticated,
                Some("no token"),
                vec![("x-refused-by", b"token")],
            );
        } else {
            self.send_http_response(
                401,
                vec![("www-authenticate", "Bearer")],
                Some(b"no token\n"),
            );
        }
        Action::Pause
    }
}

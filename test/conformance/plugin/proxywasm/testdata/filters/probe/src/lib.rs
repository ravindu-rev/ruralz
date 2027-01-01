// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//! Reports what it gets from its host as log lines `<name>=<value>`.

use std::time::UNIX_EPOCH;

use log::info;
use proxy_wasm::hostcalls;
use proxy_wasm::traits::{Context, HttpContext, RootContext};
use proxy_wasm::types::{Action, ContextType, LogLevel, MetricType};

proxy_wasm::main! {{
    proxy_wasm::set_log_level(LogLevel::Trace);
    proxy_wasm::set_root_context(|_| -> Box<dyn RootContext> { Box::new(Root) });
}}

struct Root;

impl Context for Root {}

impl RootContext for Root {
    fn on_vm_start(&mut self, size: usize) -> bool {
        info!("vm={size}");
        true
    }

    fn on_configure(&mut self, size: usize) -> bool {
        let text = self.get_plugin_configuration().unwrap_or_default();
        info!("configuration={size} {}", String::from_utf8_lossy(&text));
        true
    }

    fn create_http_context(&self, id: u32) -> Option<Box<dyn HttpContext>> {
        Some(Box::new(Probe { id }))
    }

    fn get_type(&self) -> Option<ContextType> {
        Some(ContextType::HttpContext)
    }
}

/// The context of a request.
struct Probe {
    id: u32,
}

impl Probe {
    /// Reports the properties at paths, whose segments a dot separates: the text of one,
    /// or its number when it is eight bytes that are no text.
    fn properties(&self, paths: &[&str]) {
        for path in paths {
            let value = match self.get_property(path.split('.').collect()) {
                None => "absent".to_string(),
                Some(v) => match v.as_slice().try_into() {
                    Ok(number) if v.contains(&0) => i64::from_le_bytes(number).to_string(),
                    _ => String::from_utf8_lossy(&v).into_owned(),
                },
            };
            info!("{path}={value}");
        }
    }
}

impl Context for Probe {
    fn on_done(&mut self) -> bool {
        info!("done={}", self.id);
        true
    }
}

impl Drop for Probe {
    fn drop(&mut self) {
        info!("deleted={}", self.id);
    }
}

impl HttpContext for Probe {
    fn on_http_request_headers(&mut self, count: usize, end_of_stream: bool) -> Action {
        info!("request={count} {end_of_stream}");
        for (name, value) in self.get_http_request_headers() {
            info!("request {name}={value}");
        }
        self.properties(&[
            "plugin_name",
            "plugin_root_id",
            "plugin_vm_id",
            "request.path",
            "request.url_path",
            "request.query",
            "request.host",
            "request.method",
            "request.protocol",
            "request.headers.accept",
            "source.address",
            "source.port",
            "request.time",
            "node.id",
        ]);
        self.set_property(vec!["probe", "state"], Some(b"kept"));

        let now = self.get_current_time().duration_since(UNIX_EPOCH).unwrap();
        info!("time={}", now.as_millis());
        info!("level={}", hostcalls::get_log_level().unwrap() as u32);
        info!("foreign={:?}", self.call_foreign_function("none", None));

        let counter = hostcalls::define_metric(MetricType::Counter, "requests").unwrap();
        hostcalls::increment_metric(counter, 2).unwrap();
        let gauge = hostcalls::define_metric(MetricType::Gauge, "open").unwrap();
        hostcalls::record_metric(gauge, 7).unwrap();
        hostcalls::increment_metric(gauge, -3).unwrap();
        info!(
            "metrics={} {}",
            hostcalls::get_metric(counter).unwrap(),
            hostcalls::get_metric(gauge).unwrap()
        );
        Action::Continue
    }

    fn on_http_response_headers(&mut self, count: usize, end_of_stream: bool) -> Action {
        info!("response={count} {end_of_stream}");
        for (name, value) in self.get_http_response_headers() {
            info!("response {name}={value}");
        }
        self.properties(&["probe.state", "response.code", "response.headers.server"]);
        Action::Continue
    }

    fn on_log(&mut self) {
        info!("log={}", self.id);
        self.properties(&["request.path", "request.duration", "response.code"]);
    }
}

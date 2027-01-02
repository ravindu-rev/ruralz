// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//! Holds each request until the next tick of its timer, which lets every waiting one go
//! on with the number of the tick in `x-tick` and the period of the timer in `x-period`.
//! Its configuration is the period in milliseconds.

use std::cell::{Cell, RefCell};
use std::time::Duration;

use log::info;
use proxy_wasm::hostcalls;
use proxy_wasm::traits::{Context, HttpContext, RootContext};
use proxy_wasm::types::{Action, ContextType, LogLevel, MapType};

proxy_wasm::main! {{
    proxy_wasm::set_log_level(LogLevel::Info);
    proxy_wasm::set_root_context(|_| -> Box<dyn RootContext> { Box::new(Root::default()) });
}}

thread_local! {
    /// The contexts of the requests that wait.
    static WAITING: RefCell<Vec<u32>> = const { RefCell::new(Vec::new()) };
    /// The ticks so far.
    static TICKS: Cell<u32> = const { Cell::new(0) };
}

#[derive(Default)]
struct Root {
    period: u64,
}

impl Context for Root {}

impl RootContext for Root {
    fn on_configure(&mut self, _size: usize) -> bool {
        let period = self.get_plugin_configuration().unwrap_or_default();
        let Ok(period) = String::from_utf8_lossy(&period).parse() else {
            return false;
        };
        self.period = period;
        self.set_tick_period(Duration::from_millis(period));
        true
    }

    fn on_tick(&mut self) {
        let tick = TICKS.get() + 1;
        TICKS.set(tick);
        for id in WAITING.take() {
            hostcalls::set_effective_context(id).unwrap();
            for (name, value) in [("x-tick", u64::from(tick)), ("x-period", self.period)] {
                hostcalls::add_map_value(MapType::HttpRequestHeaders, name, &value.to_string())
                    .unwrap();
            }
            hostcalls::resume_http_request().unwrap();
        }
    }

    fn create_http_context(&self, id: u32) -> Option<Box<dyn HttpContext>> {
        Some(Box::new(Timer { id }))
    }

    fn get_type(&self) -> Option<ContextType> {
        Some(ContextType::HttpContext)
    }
}

/// The context of a request.
struct Timer {
    id: u32,
}

impl Context for Timer {
    fn on_done(&mut self) -> bool {
        // A request can end before its tick.
        WAITING.with_borrow_mut(|w| w.retain(|id| *id != self.id));
        true
    }
}

impl HttpContext for Timer {
    fn on_http_request_headers(&mut self, _count: usize, _end_of_stream: bool) -> Action {
        WAITING.with_borrow_mut(|w| w.push(self.id));
        let path = self.get_http_request_header(":path").unwrap_or_default();
        info!("held {path}");
        Action::Pause
    }
}

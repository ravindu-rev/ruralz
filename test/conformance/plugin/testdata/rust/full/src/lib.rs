// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The Rust PDK's conformance guest: every Host Function through the PDK,
//! in every Phase, the case a request's `x-case` header names. It reports
//! what it reads as log lines `key=value`, which the suite compares
//! (test/conformance/plugin).

#![no_std]

extern crate alloc;

use alloc::format;
use alloc::string::String;
use alloc::vec::Vec;
use core::cell::RefCell;

use ruralz_pdk::abi::{Alg, ConsumerInfoField, Err, Level, RequestInfoField};
use ruralz_pdk::{CANNOT_DECIDE, CONTINUE, END_STREAM, Key, RESPOND};

#[global_allocator]
static ALLOCATOR: ruralz_pdk::allocator::Allocator = ruralz_pdk::allocator::Allocator::new();

/// What `rz_configure` received: the secret's value, the key handles and
/// the raw config.
struct Config {
    token: String,
    signer: i32,
    es: i32,
    raw: String,
}

/// The configured config; a guest runs one thread.
struct Cell(RefCell<Option<Config>>);

unsafe impl Sync for Cell {}

static CONFIG: Cell = Cell(RefCell::new(None));

ruralz_pdk::plugin!(configure = configure);

fn configure(b: &[u8]) -> bool {
    let Ok(raw) = core::str::from_utf8(b) else {
        return false;
    };
    let cfg = Config {
        token: field_str(raw, "token").unwrap_or_default(),
        signer: field_num(raw, "signer").unwrap_or(0),
        es: field_num(raw, "es").unwrap_or(0),
        raw: String::from(raw),
    };
    *CONFIG.0.borrow_mut() = Some(cfg);
    true
}

/// The string member `key` of a canonical JSON object.
fn field_str(raw: &str, key: &str) -> Option<String> {
    let start = raw.find(&format!("\"{key}\":\""))? + key.len() + 4;
    let end = raw[start..].find('"')? + start;
    Some(String::from(&raw[start..end]))
}

/// The integer member `key` of a canonical JSON object.
fn field_num(raw: &str, key: &str) -> Option<i32> {
    let start = raw.find(&format!("\"{key}\":"))? + key.len() + 3;
    let end = raw[start..]
        .find(|c: char| !c.is_ascii_digit())
        .map_or(raw.len(), |e| e + start);
    raw[start..end].parse().ok()
}

fn report(key: &str, value: &str) {
    let _ = ruralz_pdk::log(Level::Info, &format!("{key}={value}"));
}

fn err_name(e: Err) -> &'static str {
    match e {
        Err::Absent => "absent",
        Err::Phase => "phase",
        Err::Budget => "budget",
        Err::Limit => "limit",
        Err::Unavailable => "unavailable",
        Err::Invalid => "invalid",
        Err::Denied => "denied",
        Err::Unspecified => "error",
    }
}

fn value(r: Result<Vec<u8>, Err>) -> String {
    match r {
        Ok(b) => String::from_utf8_lossy(&b).into_owned(),
        Err(e) => format!("!{}", err_name(e)),
    }
}

fn unit(r: Result<(), Err>) -> String {
    value(r.map(|()| Vec::new()))
}

fn hex(b: &[u8]) -> String {
    let mut s = String::new();
    for x in b {
        s.push_str(&format!("{x:02x}"));
    }
    s
}

fn case() -> Vec<u8> {
    ruralz_pdk::request_header("x-case").unwrap_or_default()
}

fn upper(b: &[u8]) -> Vec<u8> {
    b.to_ascii_uppercase()
}

#[unsafe(no_mangle)]
pub extern "C" fn rz_on_request_headers() -> i32 {
    match case().as_slice() {
        b"info" => {
            for f in 0..=6 {
                let field = RequestInfoField::from_i32(f).unwrap_or(RequestInfoField::Method);
                report(
                    &format!("info.{f}"),
                    &value(ruralz_pdk::request_info(field)),
                );
            }
        }
        b"headers" => {
            report("get", &value(ruralz_pdk::request_header("x-one")));
            let auth = ruralz_pdk::request_header("authorization");
            report(
                "authlen",
                &value(auth.map(|a| format!("{}", a.len()).into_bytes())),
            );
            report(
                "missing",
                &value(ruralz_pdk::request_header("x-missing").map(|_| Vec::new())),
            );
            let list = ruralz_pdk::request_headers().map(|hs| {
                let parts: Vec<String> = hs
                    .iter()
                    .map(|h| format!("{}:{}", h.name, String::from_utf8_lossy(&h.value)))
                    .collect();
                parts.join(",").into_bytes()
            });
            report("list", &value(list));
            report(
                "set",
                &unit(ruralz_pdk::set_request_header("x-set", b"yes")),
            );
            report(
                "longvalue",
                &unit(ruralz_pdk::set_request_header(
                    "x-set",
                    &[b'v'; (8 << 10) + 1],
                )),
            );
            report("remove", &unit(ruralz_pdk::remove_request_header("x-gone")));
            report(
                "badname",
                &unit(ruralz_pdk::set_request_header("bad name", b"v")),
            );
        }
        b"consumer" => {
            for f in 0..=4 {
                let field = ConsumerInfoField::from_i32(f).unwrap_or(ConsumerInfoField::Name);
                report(
                    &format!("consumer.{f}"),
                    &value(ruralz_pdk::consumer_info(field)),
                );
            }
        }
        b"respond" => {
            if ruralz_pdk::send_response(451, b"blocked").is_err() {
                return CANNOT_DECIDE;
            }
            return RESPOND;
        }
        b"context" => report("set", &unit(ruralz_pdk::context_set("k", b"v1"))),
        b"context-fresh" => report("ctx", &value(ruralz_pdk::context_get("k"))),
        b"state" => report(
            "incr",
            &value(ruralz_pdk::state_incr("hits", 2, 60000).map(|n| format!("{n}").into_bytes())),
        ),
        b"state-get" => report("get", &value(ruralz_pdk::state_get("hits"))),
        b"state-budget" => {
            let _ = ruralz_pdk::state_incr("hits", 1, 60000);
            report(
                "second",
                &value(ruralz_pdk::state_get("hits").map(|_| Vec::new())),
            );
        }
        b"metric" => {
            report("ok", &unit(ruralz_pdk::metric_add("hits", 1)));
            report("bad", &unit(ruralz_pdk::metric_add("Bad Name", 1)));
            report("negative", &unit(ruralz_pdk::metric_add("hits", -1)));
        }
        b"crypto" => crypto(),
        b"clock" => {
            report(
                "now",
                &value(ruralz_pdk::clock_now().map(|n| format!("{n}").into_bytes())),
            );
            let mut b = [0u8; 4];
            report(
                "random",
                &value(ruralz_pdk::random_bytes(&mut b).map(|()| hex(&b).into_bytes())),
            );
        }
        b"log" => {
            let _ = ruralz_pdk::log(Level::Debug, "level-debug");
            let _ = ruralz_pdk::log(Level::Warn, "level-warn");
            let _ = ruralz_pdk::log(Level::Error, "level-error");
        }
        b"secret" => {
            let token = CONFIG
                .0
                .borrow()
                .as_ref()
                .map(|c| c.token.clone())
                .unwrap_or_default();
            report("token", &token);
        }
        b"trap" => panic!("conformance trap"),
        b"deadline" => loop {
            core::hint::black_box(());
        },
        b"parked" => {
            let got = ruralz_pdk::state_get("parked").map(|_| Vec::new());
            report("get", &value(got));
            loop {
                core::hint::black_box(());
            }
        }
        b"memory" => {
            let b = alloc::vec![1u8; 64 << 20];
            report("len", &format!("{}", core::hint::black_box(&b).len()));
        }
        b"advisory" => report(
            "missing",
            &value(ruralz_pdk::request_header("x-missing").map(|_| Vec::new())),
        ),
        _ => {}
    }
    CONTINUE
}

fn crypto() {
    let (signer, es, raw) = CONFIG
        .0
        .borrow()
        .as_ref()
        .map(|c| (c.signer, c.es, c.raw.clone()))
        .unwrap_or((0, 0, String::new()));
    report(
        "digest",
        &value(ruralz_pdk::digest(Alg::Sha256, b"abc").map(|d| hex(&d).into_bytes())),
    );
    report(
        "hmac",
        &value(ruralz_pdk::hmac(Alg::Sha256, b"key", b"abc").map(|d| hex(&d).into_bytes())),
    );
    report(
        "keyhmac",
        &value(Key(signer).hmac(b"abc").map(|d| hex(&d).into_bytes())),
    );
    let es = Key(es);
    let sig = es.sign(b"abc");
    report(
        "signlen",
        &value(sig.clone().map(|s| format!("{}", s.len()).into_bytes())),
    );
    let sig = sig.unwrap_or_default();
    report(
        "verify",
        &value(es.verify(b"abc", &sig).map(|()| b"ok".to_vec())),
    );
    report(
        "verifybad",
        &value(es.verify(b"abd", &sig).map(|()| b"ok".to_vec())),
    );
    report("unknownkey", &value(Key(99).hmac(b"abc")));
    report("handles", &format!("{signer},{}", es.0));
    let keyless = !raw.contains("PRIVATE KEY") && !raw.contains("hmac-secret");
    report("keyless", if keyless { "true" } else { "false" });
}

#[unsafe(no_mangle)]
pub extern "C" fn rz_on_request_body() -> i32 {
    if case() == b"body" {
        let b = ruralz_pdk::request_body();
        report(
            "len",
            &value(b.clone().map(|b| format!("{}", b.len()).into_bytes())),
        );
        report(
            "replace",
            &unit(ruralz_pdk::replace_request_body(&upper(
                &b.unwrap_or_default(),
            ))),
        );
    }
    CONTINUE
}

#[unsafe(no_mangle)]
pub extern "C" fn rz_on_route() -> i32 {
    CONTINUE
}

#[unsafe(no_mangle)]
pub extern "C" fn rz_on_upstream_request() -> i32 {
    if case() == b"upstream" {
        report("set", &unit(ruralz_pdk::set_request_header("x-leg", b"1")));
    }
    CONTINUE
}

#[unsafe(no_mangle)]
pub extern "C" fn rz_on_upstream_response_headers() -> i32 {
    if case() == b"response" {
        report("up", &value(ruralz_pdk::response_header("x-up")));
        report(
            "set",
            &unit(ruralz_pdk::set_response_header("x-seen", b"1")),
        );
    }
    CONTINUE
}

#[unsafe(no_mangle)]
pub extern "C" fn rz_on_upstream_response_body() -> i32 {
    if case() == b"response" {
        let b = ruralz_pdk::response_body();
        report("body", &value(b.clone()));
        report(
            "replace",
            &unit(ruralz_pdk::replace_response_body(&upper(
                &b.unwrap_or_default(),
            ))),
        );
    }
    CONTINUE
}

#[unsafe(no_mangle)]
pub extern "C" fn rz_on_response() -> i32 {
    match case().as_slice() {
        b"response" => report(
            "final",
            &unit(ruralz_pdk::set_response_header("x-final", b"1")),
        ),
        b"context" => report("ctx", &value(ruralz_pdk::context_get("k"))),
        // request_header_set is not valid in onResponse: ERR_PHASE is
        // sticky, so the call fails whatever the guest returns.
        b"sticky" => {
            let _ = ruralz_pdk::set_request_header("x", b"y");
        }
        _ => {}
    }
    CONTINUE
}

#[unsafe(no_mangle)]
pub extern "C" fn rz_on_log() -> i32 {
    CONTINUE
}

#[unsafe(no_mangle)]
pub extern "C" fn rz_on_chunk() -> i32 {
    let r = ruralz_pdk::read_chunk();
    let (b, dir) = match r {
        Ok((b, d)) => (b, d as i32),
        Err(e) => {
            report("chunk", &format!("!{}", err_name(e)));
            return CONTINUE;
        }
    };
    report("chunk", &String::from_utf8_lossy(&b));
    report("dir", &format!("{dir}"));
    report("replace", &unit(ruralz_pdk::replace_chunk(&upper(&b))));
    if b == b"end" { END_STREAM } else { CONTINUE }
}

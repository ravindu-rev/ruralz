// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The modules a script imports. Each Host Function is a module of its own,
//! `ruralz:` and the function's name in the ABI, that exports the function
//! under that name; `ruralz:engine` holds the class of their errors and the
//! conversions between text and bytes. A bundler that drops what a script
//! does not use therefore leaves exactly the Host Functions it does use, which
//! `ruralz plugin build` reads.
//!
//! A function that reads a value which may be absent returns `undefined` for
//! `ERR_ABSENT`. Every other error of a Host Function throws a `HostError`,
//! and an argument of the wrong type a `TypeError`.

use std::ffi::{CStr, c_char, c_int, c_void};
use std::ops::Range;
use std::{ptr, slice};

use rquickjs_sys as qjs;
use ruralz_pdk::abi::{Alg, ConsumerInfoField, Level, RequestInfoField};
use ruralz_pdk::{Error, Header, Key};

use crate::plugin;
use crate::value::{self, Context, Data, Text, Thrown, Value};

/// What the name of every module starts with.
const SCHEME: &[u8] = b"ruralz:";
/// The rest of the name of the module that is no Host Function.
const ENGINE: &[u8] = b"engine";
/// The export of that module that holds the class of the Host Functions'
/// errors.
const HOST_ERROR: &CStr = c"HostError";

/// Why a function returns no value.
enum Stop {
    /// It threw an exception.
    Thrown,
    /// The host returned an error.
    Refused(Error),
}

impl From<Thrown> for Stop {
    fn from(_: Thrown) -> Self {
        Stop::Thrown
    }
}

impl From<Error> for Stop {
    fn from(e: Error) -> Self {
        Stop::Refused(e)
    }
}

type Reply = Result<Value, Stop>;

/// One function a script may import.
struct Function {
    name: &'static CStr,
    /// The number of its arguments.
    arity: usize,
    call: fn(&Args) -> Reply,
}

/// The functions: the Host Functions, each with the name of its import, then
/// those of `ruralz:engine`.
const FUNCTIONS: &[Function] = &[
    function(c"clock_now", 0, clock_now),
    function(c"random_bytes", 1, random_bytes),
    function(c"log", 2, log),
    function(c"request_info", 1, request_info),
    function(c"request_header_get", 2, request_header_get),
    function(c"request_headers_list", 1, request_headers_list),
    function(c"request_header_set", 2, request_header_set),
    function(c"request_header_remove", 1, request_header_remove),
    function(c"request_body_read", 2, request_body_read),
    function(c"request_body_replace", 1, request_body_replace),
    function(c"consumer_info", 1, consumer_info),
    function(c"response_header_get", 2, response_header_get),
    function(c"response_header_set", 2, response_header_set),
    function(c"response_body_read", 2, response_body_read),
    function(c"response_body_replace", 1, response_body_replace),
    function(c"response_send", 2, response_send),
    function(c"chunk_read", 0, chunk_read),
    function(c"chunk_replace", 1, chunk_replace),
    function(c"context_get", 2, context_get),
    function(c"context_set", 2, context_set),
    function(c"state_get", 1, state_get),
    function(c"state_incr", 3, state_incr),
    function(c"metric_add", 2, metric_add),
    function(c"crypto_digest", 2, crypto_digest),
    function(c"crypto_hmac", 3, crypto_hmac),
    function(c"crypto_key_sign", 2, crypto_key_sign),
    function(c"crypto_key_verify", 3, crypto_key_verify),
    function(c"crypto_key_hmac", 2, crypto_key_hmac),
    function(c"text_encode", 1, text_encode),
    function(c"text_decode", 1, text_decode),
];

/// The index of `clock_now` in [`FUNCTIONS`].
const CLOCK_NOW: usize = 0;
/// The index of `random_bytes` in [`FUNCTIONS`].
const RANDOM_BYTES: usize = 1;
/// The index of the first function of `ruralz:engine` in [`FUNCTIONS`].
const FIRST_OF_ENGINE: usize = FUNCTIONS.len() - 2;

const fn function(name: &'static CStr, arity: usize, call: fn(&Args) -> Reply) -> Function {
    Function { name, arity, call }
}

/// Returns the functions of the module `name`, as indexes of [`FUNCTIONS`].
fn functions(name: &CStr) -> Option<Range<usize>> {
    let name = name.to_bytes().strip_prefix(SCHEME)?;
    if name == ENGINE {
        return Some(FIRST_OF_ENGINE..FUNCTIONS.len());
    }
    let i = FUNCTIONS[..FIRST_OF_ENGINE]
        .iter()
        .position(|f| f.name.to_bytes() == name)?;
    Some(i..i + 1)
}

/// Returns the module `name`, for the first import of it.
pub unsafe extern "C" fn load(
    cx: *mut qjs::JSContext,
    name: *const c_char,
    _: *mut c_void,
) -> *mut qjs::JSModuleDef {
    let Some(functions) = functions(unsafe { CStr::from_ptr(name) }) else {
        unsafe { qjs::JS_ThrowReferenceError(cx, c"there is no module '%s'".as_ptr(), name) };
        return ptr::null_mut();
    };
    let m = unsafe { qjs::JS_NewCModule(cx, name, Some(fill)) };
    if m.is_null() {
        return m;
    }
    let error = (functions.start == FIRST_OF_ENGINE).then_some(HOST_ERROR);
    let first = Context(cx).number(functions.start as i32);
    let ready = unsafe { qjs::JS_SetModulePrivateValue(cx, m, first.into_raw()) } == 0
        && FUNCTIONS[functions]
            .iter()
            .map(|f| f.name)
            .chain(error)
            .all(|name| unsafe { qjs::JS_AddModuleExport(cx, m, name.as_ptr()) } == 0);
    if ready { m } else { ptr::null_mut() }
}

/// Sets the exports of the module `m`, before the script that imports it runs.
unsafe extern "C" fn fill(cx: *mut qjs::JSContext, m: *mut qjs::JSModuleDef) -> c_int {
    let cx = Context(cx);
    let set = |name: &CStr, v: Result<Value, Thrown>| match v {
        Ok(v) => unsafe { qjs::JS_SetModuleExport(cx.0, m, name.as_ptr(), v.into_raw()) == 0 },
        Err(Thrown) => false,
    };
    let function = |i: usize| set(FUNCTIONS[i].name, javascript(cx, i));
    let first = value::integer(unsafe { qjs::JS_GetModulePrivateValue(cx.0, m) });
    let filled = match first.map(|i| i as usize) {
        Some(FIRST_OF_ENGINE) => {
            (FIRST_OF_ENGINE..FUNCTIONS.len()).all(function)
                && set(HOST_ERROR, plugin::host_error())
        }
        Some(i) => function(i),
        None => false,
    };
    if filled { 0 } else { -1 }
}

/// Returns the function `i` for JavaScript to call.
fn javascript(cx: Context, i: usize) -> Result<Value, Thrown> {
    let f = &FUNCTIONS[i];
    let run = qjs::JSCFunctionType {
        generic_magic: Some(run),
    };
    cx.own(unsafe {
        qjs::JS_NewCFunction2(
            cx.0,
            run.generic,
            f.name.as_ptr(),
            f.arity as c_int,
            qjs::JSCFunctionEnum_JS_CFUNC_generic_magic,
            i as c_int,
        )
    })
}

/// Returns `clock_now` when the Plugin does not hold `clock.read`, else
/// `undefined`.
pub fn denied_clock(cx: Context) -> Result<Value, Thrown> {
    match ruralz_pdk::clock_now() {
        Err(Error::Denied) => javascript(cx, CLOCK_NOW),
        _ => Ok(cx.undefined()),
    }
}

/// Returns `random_bytes` when the Plugin does not hold `random.read`, else
/// `undefined`.
pub fn denied_random(cx: Context) -> Result<Value, Thrown> {
    match ruralz_pdk::random_bytes(&mut []) {
        Err(Error::Denied) => javascript(cx, RANDOM_BYTES),
        _ => Ok(cx.undefined()),
    }
}

/// Runs the function `i` for JavaScript.
unsafe extern "C" fn run(
    cx: *mut qjs::JSContext,
    _: qjs::JSValue,
    _: c_int,
    argv: *mut qjs::JSValue,
    i: c_int,
) -> qjs::JSValue {
    let cx = Context(cx);
    let f = &FUNCTIONS[i as usize];
    // The engine passes at least as many arguments as the function declares,
    // undefined for those the script left out.
    let args = Args {
        cx,
        values: match f.arity {
            0 => &[],
            n => unsafe { slice::from_raw_parts(argv, n) },
        },
    };
    match (f.call)(&args) {
        Ok(v) => v.into_raw(),
        Err(Stop::Thrown) => qjs::JS_EXCEPTION,
        Err(Stop::Refused(e)) => {
            plugin::refused(cx, f.name, e);
            qjs::JS_EXCEPTION
        }
    }
}

/// The arguments of one call.
struct Args<'a> {
    cx: Context,
    values: &'a [qjs::JSValue],
}

impl Args<'_> {
    /// Returns the argument `i`, a string.
    fn text(&self, i: usize) -> Result<Text, Stop> {
        if !unsafe { qjs::JS_IsString(self.values[i]) } {
            return Err(self
                .cx
                .type_error(c"a name, key or message is a string")
                .into());
        }
        Ok(value::text(self.cx, self.values[i])?)
    }

    /// Returns the argument `i`, a string or a `Uint8Array`.
    fn data(&self, i: usize) -> Result<Data, Stop> {
        let v = self.values[i];
        if unsafe { qjs::JS_IsString(v) } {
            return Ok(Data::Text(value::text(self.cx, v)?));
        }
        match value::view(self.cx, v)? {
            Some(d) => Ok(d),
            None => Err(self
                .cx
                .type_error(c"data is a string or a Uint8Array")
                .into()),
        }
    }

    /// Reports whether the argument `i` is `true`.
    fn flag(&self, i: usize) -> bool {
        self.values[i] == qjs::JS_TRUE
    }

    /// Returns the argument `i`, a number or bigint that fits 64 bits.
    fn int64(&self, i: usize) -> Result<i64, Stop> {
        let v = self.values[i];
        if unsafe { qjs::JS_IsBigInt(v) } {
            let mut n = 0;
            if unsafe { qjs::JS_ToBigInt64(self.cx.0, &mut n, v) } < 0 {
                return Err(Stop::Thrown);
            }
            // The conversion keeps the low 64 bits of a larger one.
            let kept = self.cx.bigint(n)?;
            if unsafe { qjs::JS_IsStrictEqual(self.cx.0, v, kept.raw()) } {
                return Ok(n);
            }
        } else if !unsafe { qjs::JS_IsNumber(v) } {
            return Err(self
                .cx
                .type_error(c"an amount is a number or a bigint")
                .into());
        } else if let Some(n) = value::integer(v) {
            return Ok(n);
        }
        Err(self
            .cx
            .range_error(c"an amount is an integer from -2^63 to 2^63-1")
            .into())
    }

    /// Returns the argument `i`, a count of bytes.
    fn count(&self, i: usize) -> Result<usize, Stop> {
        match value::integer(self.values[i]) {
            Some(n) if (0..=i64::from(i32::MAX)).contains(&n) => Ok(n as usize),
            _ => Err(self
                .cx
                .range_error(c"a length is an integer from 0 to 2^31-1")
                .into()),
        }
    }

    /// Returns the argument `i`, a value of the enum `T` of the ABI.
    fn choice<T>(&self, i: usize, from: fn(i32) -> Option<T>) -> Result<T, Stop> {
        value::integer(self.values[i])
            .and_then(|n| i32::try_from(n).ok())
            .and_then(from)
            .ok_or_else(|| {
                self.cx
                    .type_error(c"a level, field or algorithm is a constant of the PDK")
                    .into()
            })
    }

    /// Returns the argument `i`, the handle of a key.
    fn key(&self, i: usize) -> Result<Key, Stop> {
        match value::integer(self.values[i]).map(i32::try_from) {
            Some(Ok(n)) => Ok(Key(n)),
            _ => Err(self
                .cx
                .type_error(c"a key is a handle the config holds")
                .into()),
        }
    }

    /// Returns a value the host gave, as a `Uint8Array` when `bytes`, else as
    /// text; `undefined` for an absent one.
    fn output(&self, r: Result<Vec<u8>, Error>, bytes: bool) -> Reply {
        match r {
            Ok(b) if bytes => Ok(self.cx.bytes(&b)?),
            Ok(b) => Ok(self.cx.string(&b)?),
            Err(Error::Absent) => Ok(self.cx.undefined()),
            Err(e) => Err(e.into()),
        }
    }

    /// Returns `undefined` when the host accepted a call.
    fn done(&self, r: Result<(), Error>) -> Reply {
        r?;
        Ok(self.cx.undefined())
    }

    /// Reads a body: all of it without arguments, else at most as many bytes
    /// as the second argument from the offset that is the first.
    fn body(
        &self,
        all: fn() -> Result<Vec<u8>, Error>,
        read: fn(i64, &mut [u8]) -> Result<usize, Error>,
    ) -> Reply {
        if self.values[0] == qjs::JS_UNDEFINED {
            return Ok(self.cx.bytes(&all()?)?);
        }
        let offset = self.int64(0)?;
        let mut b = self.buffer(1)?;
        let n = read(offset, &mut b)?;
        Ok(self.cx.bytes(&b[..n])?)
    }

    /// Returns a buffer of as many bytes as the argument `i` counts.
    fn buffer(&self, i: usize) -> Result<Vec<u8>, Stop> {
        let n = self.count(i)?;
        let mut b = Vec::new();
        if b.try_reserve_exact(n).is_err() {
            return Err(self
                .cx
                .range_error(c"a length is past the memory of the Plugin")
                .into());
        }
        b.resize(n, 0);
        Ok(b)
    }
}

fn log(a: &Args) -> Reply {
    a.done(ruralz_pdk::log(a.choice(0, Level::from_i32)?, &a.text(1)?))
}

fn clock_now(a: &Args) -> Reply {
    Ok(a.cx.bigint(ruralz_pdk::clock_now()?)?)
}

fn random_bytes(a: &Args) -> Reply {
    let mut b = a.buffer(0)?;
    ruralz_pdk::random_bytes(&mut b)?;
    Ok(a.cx.bytes(&b)?)
}

fn request_info(a: &Args) -> Reply {
    let info = ruralz_pdk::request_info(a.choice(0, RequestInfoField::from_i32)?)?;
    Ok(a.cx.string(&info)?)
}

fn request_header_get(a: &Args) -> Reply {
    a.output(ruralz_pdk::request_header(&a.text(0)?), a.flag(1))
}

fn request_headers_list(a: &Args) -> Reply {
    let list = a.cx.array()?;
    for (i, Header { name, value }) in ruralz_pdk::request_headers()?.into_iter().enumerate() {
        let field = a.cx.object()?;
        field.define(c"name", a.cx.string(name.as_bytes())?)?;
        field.define(c"value", a.output(Ok(value), a.flag(0))?)?;
        list.define_element(i as u32, field)?;
    }
    Ok(list)
}

fn request_header_set(a: &Args) -> Reply {
    a.done(ruralz_pdk::set_request_header(&a.text(0)?, &a.data(1)?))
}

fn request_header_remove(a: &Args) -> Reply {
    a.done(ruralz_pdk::remove_request_header(&a.text(0)?))
}

fn request_body_read(a: &Args) -> Reply {
    a.body(ruralz_pdk::request_body, ruralz_pdk::read_request_body)
}

fn request_body_replace(a: &Args) -> Reply {
    a.done(ruralz_pdk::replace_request_body(&a.data(0)?))
}

fn consumer_info(a: &Args) -> Reply {
    a.output(
        ruralz_pdk::consumer_info(a.choice(0, ConsumerInfoField::from_i32)?),
        false,
    )
}

fn response_header_get(a: &Args) -> Reply {
    a.output(ruralz_pdk::response_header(&a.text(0)?), a.flag(1))
}

fn response_header_set(a: &Args) -> Reply {
    a.done(ruralz_pdk::set_response_header(&a.text(0)?, &a.data(1)?))
}

fn response_body_read(a: &Args) -> Reply {
    a.body(ruralz_pdk::response_body, ruralz_pdk::read_response_body)
}

fn response_body_replace(a: &Args) -> Reply {
    a.done(ruralz_pdk::replace_response_body(&a.data(0)?))
}

fn response_send(a: &Args) -> Reply {
    // The host refuses a status outside 200 to 599, so 0 stands for one that
    // does not fit the parameter.
    let status = value::integer(a.values[0])
        .and_then(|n| u16::try_from(n).ok())
        .unwrap_or(0);
    a.done(ruralz_pdk::send_response(status, &a.data(1)?))
}

fn chunk_read(a: &Args) -> Reply {
    let (data, direction) = ruralz_pdk::read_chunk()?;
    let chunk = a.cx.object()?;
    chunk.define(c"data", a.cx.bytes(&data)?)?;
    chunk.define(c"direction", a.cx.number(direction as i32))?;
    Ok(chunk)
}

fn chunk_replace(a: &Args) -> Reply {
    a.done(ruralz_pdk::replace_chunk(&a.data(0)?))
}

fn context_get(a: &Args) -> Reply {
    a.output(ruralz_pdk::context_get(&a.text(0)?), a.flag(1))
}

fn context_set(a: &Args) -> Reply {
    a.done(ruralz_pdk::context_set(&a.text(0)?, &a.data(1)?))
}

fn state_get(a: &Args) -> Reply {
    a.output(ruralz_pdk::state_get(&a.text(0)?), false)
}

fn state_incr(a: &Args) -> Reply {
    let n = ruralz_pdk::state_incr(&a.text(0)?, a.int64(1)?, a.int64(2)?)?;
    Ok(a.cx.bigint(n)?)
}

fn metric_add(a: &Args) -> Reply {
    a.done(ruralz_pdk::metric_add(&a.text(0)?, a.int64(1)?))
}

fn crypto_digest(a: &Args) -> Reply {
    let sum = ruralz_pdk::digest(a.choice(0, Alg::from_i32)?, &a.data(1)?)?;
    Ok(a.cx.bytes(&sum)?)
}

fn crypto_hmac(a: &Args) -> Reply {
    let sum = ruralz_pdk::hmac(a.choice(0, Alg::from_i32)?, &a.data(1)?, &a.data(2)?)?;
    Ok(a.cx.bytes(&sum)?)
}

fn crypto_key_sign(a: &Args) -> Reply {
    let signature = a.key(0)?.sign(&a.data(1)?)?;
    Ok(a.cx.bytes(&signature)?)
}

fn crypto_key_verify(a: &Args) -> Reply {
    match a.key(0)?.verify(&a.data(1)?, &a.data(2)?) {
        Ok(()) => Ok(a.cx.boolean(true)),
        Err(Error::Invalid) => Ok(a.cx.boolean(false)),
        Err(e) => Err(e.into()),
    }
}

fn crypto_key_hmac(a: &Args) -> Reply {
    let sum = a.key(0)?.hmac(&a.data(1)?)?;
    Ok(a.cx.bytes(&sum)?)
}

fn text_encode(a: &Args) -> Reply {
    Ok(a.cx.bytes(a.text(0)?.as_bytes())?)
}

fn text_decode(a: &Args) -> Reply {
    Ok(a.cx.string(&a.data(0)?)?)
}

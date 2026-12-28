// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The Plugin: its script, the handlers it exports and what becomes of
//! their results and errors.

use std::cell::{Cell, OnceCell, RefCell};
use std::ffi::{CStr, c_int, c_void};
use std::fmt::Display;
use std::{mem, ptr, slice};

use rquickjs_sys as qjs;
use ruralz_pdk::abi::Level;
use ruralz_pdk::{CANNOT_DECIDE, Error, sticky};

use crate::local::Local;
use crate::value::{Context, Thrown, Value};
use crate::{PHASES, heap, host, script};

/// The file name of the script in the positions of an error.
const SCRIPT: &CStr = c"plugin.js";
/// The export of the script that receives the config.
const CONFIGURE: &CStr = c"configure";
/// The stack JavaScript may use, about a thousand calls deep: an endless
/// recursion is then a `RangeError` that names the function, well before the
/// default deadline. The rest of the module's stack (.cargo/config.toml) is
/// for the engine's own calls at that depth.
const MAX_STACK: usize = 256 << 10;
/// The result of a Phase whose handler returned no result: the host fails
/// the call with RZ-PLG-007, as for any number the ABI does not define.
const NO_RESULT: i32 = i32::MAX;

/// What a failed allocation tells.
const OUT_OF_MEMORY: &str = "out of memory";

/// The Plugin once its script ran.
struct Plugin {
    runtime: *mut qjs::JSRuntime,
    cx: Context,
    /// The handlers of the Phases, in the order of [`PHASES`].
    phases: Vec<Option<Value>>,
    configure: Option<Value>,
}

static PLUGIN: Local<OnceCell<Plugin>> = Local(OnceCell::new());
/// The class of the errors the Host Functions throw.
static HOST_ERROR: Local<OnceCell<Value>> = Local(OnceCell::new());
/// The first Host Function that ended the call under way with a sticky
/// error, and the error.
static ENDED: Local<Cell<Option<(&CStr, Error)>>> = Local(Cell::new(None));
/// The rejected promises nothing handles, each with its reason.
static REJECTED: Local<RefCell<Vec<(Value, Value)>>> = Local(RefCell::new(Vec::new()));

/// The clock of the engine, in microseconds since the Unix epoch.
#[unsafe(no_mangle)]
extern "C" fn __rquickjs_host_now_us() -> f64 {
    match ruralz_pdk::clock_now() {
        Ok(ns) => (ns / 1000) as f64,
        Err(e) => {
            end(c"clock_now", e);
            0.0
        }
    }
}

/// Seeds the hash tables and `Math.random` of the engine: with random bytes
/// when the Plugin holds `random.read`, else always alike.
unsafe extern "C" fn seed(_: *mut c_void, p: *mut u8, n: qjs::size_t) -> c_int {
    let b = unsafe { slice::from_raw_parts_mut(p, n as usize) };
    if ruralz_pdk::random_bytes(b).is_err() {
        b.fill(0);
    }
    0
}

/// Creates the engine and evaluates the script. A failure traps, which
/// refuses the activation, after a line in the guest log that tells it.
pub fn initialize() {
    unsafe extern "C" {
        fn __wasm_call_ctors();
    }
    unsafe { __wasm_call_ctors() };
    let Some(script) = script::read() else {
        fail(SCRIPT, "the module holds no script");
    };
    let options = qjs::JSRuntimeOptions {
        version: qjs::JS_RUNTIME_OPTIONS_VERSION as c_int,
        malloc_functions: &heap::JS_HEAP,
        malloc_opaque: ptr::null_mut(),
        random_bytes: Some(seed),
        random_opaque: ptr::null_mut(),
    };
    let runtime = unsafe { qjs::JS_NewRuntime3(&options) };
    if runtime.is_null() {
        fail(SCRIPT, OUT_OF_MEMORY);
    }
    let cx = unsafe {
        qjs::JS_SetMaxStackSize(runtime, MAX_STACK as _);
        qjs::JS_SetHostPromiseRejectionTracker(runtime, Some(rejected), ptr::null_mut());
        qjs::JS_SetModuleLoaderFunc(runtime, None, Some(host::load), ptr::null_mut());
        Context(qjs::JS_NewContextRaw(runtime))
    };
    if cx.0.is_null() || !language(cx) {
        fail(SCRIPT, OUT_OF_MEMORY);
    }
    match load(runtime, cx, script) {
        Ok(p) => {
            if let Some((f, e)) = ENDED.0.take() {
                fail(SCRIPT, &format!("{}: {}", f.to_string_lossy(), reason(e)));
            }
            let _ = PLUGIN.0.set(p);
        }
        Err(reason) => fail(SCRIPT, &describe(&reason)),
    }
}

/// Adds the objects of the ECMAScript language to the context, and none of a
/// browser or of Node.js, which a guest has no use for.
fn language(cx: Context) -> bool {
    unsafe {
        qjs::JS_AddIntrinsicBaseObjects(cx.0) == 0
            && qjs::JS_AddIntrinsicDate(cx.0) == 0
            && qjs::JS_AddIntrinsicEval(cx.0) == 0
            && qjs::JS_AddIntrinsicRegExp(cx.0) == 0
            && qjs::JS_AddIntrinsicJSON(cx.0) == 0
            && qjs::JS_AddIntrinsicProxy(cx.0) == 0
            && qjs::JS_AddIntrinsicMapSet(cx.0) == 0
            && qjs::JS_AddIntrinsicTypedArrays(cx.0) == 0
            && qjs::JS_AddIntrinsicPromise(cx.0) == 0
            && qjs::JS_AddIntrinsicWeakRef(cx.0) == 0
    }
}

/// Evaluates the script, which a NUL byte ends, and returns the Plugin it
/// defines; else the reason it defines none.
fn load(runtime: *mut qjs::JSRuntime, cx: Context, script: &[u8]) -> Result<Plugin, Value> {
    let thrown = |Thrown| cx.exception();
    prelude(cx).map_err(thrown)?;
    let module = cx
        .own(unsafe {
            qjs::JS_Eval(
                cx.0,
                script.as_ptr().cast(),
                (script.len() - 1) as _,
                SCRIPT.as_ptr(),
                (qjs::JS_EVAL_TYPE_MODULE | qjs::JS_EVAL_FLAG_COMPILE_ONLY) as c_int,
            )
        })
        .map_err(thrown)?;
    let definition = unsafe { qjs::JS_VALUE_GET_PTR(module.raw()) };
    let evaluated = cx.own(unsafe { qjs::JS_EvalFunction(cx.0, module.into_raw()) });
    let evaluated = settle(runtime, cx, evaluated)?;
    if evaluated.is_promise() {
        cx.type_error(c"the script awaits a promise that nothing settles");
        return Err(cx.exception());
    }
    let exports = cx
        .own(unsafe { qjs::JS_GetModuleNamespace(cx.0, definition.cast()) })
        .map_err(thrown)?;
    let handler = |name: &CStr| {
        let f = exports.get(name).map_err(thrown)?;
        if f.is_undefined() {
            return Ok(None);
        }
        if !f.is_function() {
            cx.type_error(c"an export named as a Phase, or configure, is a function");
            return Err(cx.exception());
        }
        Ok(Some(f))
    };
    Ok(Plugin {
        runtime,
        cx,
        phases: PHASES
            .iter()
            .map(|n| handler(n))
            .collect::<Result<_, _>>()?,
        configure: handler(CONFIGURE)?,
    })
}

/// Runs the engine's own script, which defines the class of the Host
/// Functions' errors.
fn prelude(cx: Context) -> Result<(), Thrown> {
    const PRELUDE: &str = concat!(include_str!("prelude.js"), "\0");
    let make = cx.own(unsafe {
        qjs::JS_Eval(
            cx.0,
            PRELUDE.as_ptr().cast(),
            (PRELUDE.len() - 1) as _,
            c"ruralz:prelude".as_ptr(),
            qjs::JS_EVAL_TYPE_GLOBAL as c_int,
        )
    })?;
    let class = make.call(&[host::denied_clock(cx)?, host::denied_random(cx)?])?;
    let _ = HOST_ERROR.0.set(class);
    Ok(())
}

/// Returns the class of the errors the Host Functions throw.
pub fn host_error() -> Result<Value, Thrown> {
    HOST_ERROR.0.get().cloned().ok_or(Thrown)
}

/// Throws the error `e` of the Host Function `f`, and records it when it
/// ends the call under way.
pub fn refused(cx: Context, f: &'static CStr, e: Error) -> Thrown {
    end(f, e);
    let error = || {
        host_error()?.construct(&[
            cx.number(e as i32),
            cx.string(f.to_bytes())?,
            cx.string(reason(e).as_bytes())?,
        ])
    };
    match error() {
        Ok(v) => cx.throw(v),
        Err(Thrown) => Thrown,
    }
}

/// Records that the error `e` of the Host Function `f` ends the call under
/// way, when it is sticky.
fn end(f: &'static CStr, e: Error) {
    if sticky(e) && ENDED.0.get().is_none() {
        ENDED.0.set(Some((f, e)));
    }
}

/// Returns what the error `e` tells.
fn reason(e: Error) -> &'static str {
    match e {
        Error::Unspecified => "unknown error",
        Error::Absent => "absent",
        Error::Phase => "not valid in this Phase",
        Error::Budget => "budget exhausted",
        Error::Limit => "limit reached",
        Error::Unavailable => "unavailable",
        Error::Invalid => "invalid argument",
        Error::Denied => "Capability not granted",
    }
}

/// Returns the Plugin, whose script the host evaluated before any other call.
fn plugin() -> &'static Plugin {
    let Some(p) = PLUGIN.0.get() else {
        trap();
    };
    // The records belong to one call.
    heap::take_refused();
    ENDED.0.set(None);
    unsafe { qjs::JS_UpdateStackTop(p.runtime) };
    p
}

/// Passes the config, JSON text, to the script and reports whether it
/// accepts it: `configure` refuses by returning `false` or by throwing.
pub fn configure(config: &[u8]) -> bool {
    let p = plugin();
    let Some(f) = &p.configure else {
        return true;
    };
    let mut text = Vec::with_capacity(config.len() + 1);
    text.extend_from_slice(config);
    text.push(0);
    let parsed = p.cx.own(unsafe {
        qjs::JS_ParseJSON(
            p.cx.0,
            text.as_ptr().cast(),
            config.len() as _,
            c"config".as_ptr(),
        )
    });
    drop(text);
    let returned = parsed.and_then(|v| f.call(&[v]));
    match settle(p.runtime, p.cx, returned) {
        Err(reason) => {
            report(CONFIGURE, describe(&reason));
            false
        }
        Ok(v) => !ended(CONFIGURE) && !v.is_false(),
    }
}

/// Runs the handler of the Phase at `i` and returns the result the ABI
/// defines for it.
pub fn phase(i: usize) -> i32 {
    let p = plugin();
    let name = PHASES[i];
    let Some(f) = &p.phases[i] else {
        // The module exports only the Phases of its script.
        trap();
    };
    match settle(p.runtime, p.cx, f.call(&[])) {
        Err(reason) => {
            report(name, describe(&reason));
            // An error of the host fails the call and leaves the script as
            // it was. Any other exception is a bug of the script, whose
            // state nothing vouches for: the trap discards the instance.
            if HOST_ERROR.0.get().is_some_and(|c| reason.is_instance(c)) {
                return CANNOT_DECIDE;
            }
            trap();
        }
        Ok(_) if ended(name) => CANNOT_DECIDE,
        Ok(v) => match v.integer().map(i32::try_from) {
            Some(Ok(n)) => n,
            _ => {
                let what = if v.is_promise() {
                    "a promise that nothing settles"
                } else {
                    "no Phase result, such as CONTINUE"
                };
                report(name, format!("the handler returned {what}"));
                NO_RESULT
            }
        },
    }
}

/// Reports whether a sticky error ended the call under way, although the
/// script went on after it, and tells which in the guest log.
fn ended(name: &CStr) -> bool {
    let Some((f, e)) = ENDED.0.take() else {
        return false;
    };
    report(name, format!("{}: {}", f.to_string_lossy(), reason(e)));
    true
}

/// Runs the jobs the script queued and returns what the value `returned`
/// came to, a settled promise standing for its result: no Host Function
/// waits, so a promise the jobs leave pending stays so. An error is the
/// reason of the exception or rejection nothing handled.
fn settle(
    runtime: *mut qjs::JSRuntime,
    cx: Context,
    returned: Result<Value, Thrown>,
) -> Result<Value, Value> {
    let returned = returned.map_err(|Thrown| cx.exception());
    let jobs = loop {
        let mut of = ptr::null_mut();
        match unsafe { qjs::JS_ExecutePendingJob(runtime, &mut of) } {
            0 => break Ok(()),
            n if n < 0 => break Err(cx.exception()),
            _ => {}
        }
    };
    let rejected = mem::take(&mut *REJECTED.0.borrow_mut());
    let v = returned?;
    jobs?;
    let v = match unsafe { qjs::JS_PromiseState(cx.0, v.raw()) } {
        qjs::JSPromiseStateEnum_JS_PROMISE_REJECTED => {
            return Err(Value::of(cx, unsafe {
                qjs::JS_PromiseResult(cx.0, v.raw())
            }));
        }
        qjs::JSPromiseStateEnum_JS_PROMISE_FULFILLED => {
            Value::of(cx, unsafe { qjs::JS_PromiseResult(cx.0, v.raw()) })
        }
        _ => v,
    };
    match rejected.into_iter().next() {
        Some((_, reason)) => Err(reason),
        None => Ok(v),
    }
}

/// Keeps [`REJECTED`] for the engine: a promise enters it when it is
/// rejected with no handler, and leaves it when it gets one.
unsafe extern "C" fn rejected(
    cx: *mut qjs::JSContext,
    promise: qjs::JSValue,
    reason: qjs::JSValue,
    handled: bool,
    _: *mut c_void,
) {
    let cx = Context(cx);
    let mut list = REJECTED.0.borrow_mut();
    if handled {
        list.retain(|(p, _)| p.raw() != promise);
    } else {
        list.push((cx.share(promise), cx.share(reason)));
    }
}

/// Returns what an exception or rejection tells: its text and, for an
/// `Error`, its stack.
fn describe(reason: &Value) -> String {
    // The engine throws null when no memory is left for an error.
    if heap::take_refused() && reason.is_null() {
        return String::from(OUT_OF_MEMORY);
    }
    let text = |v: Result<Value, Thrown>| match v.and_then(|v| v.text()) {
        Ok(t) => String::from(t.trim_end()),
        Err(Thrown) => {
            drop(reason.context().exception());
            String::new()
        }
    };
    let mut out = text(Ok(reason.clone()));
    if reason.is_error() {
        let stack = text(reason.get(c"stack"));
        if !stack.is_empty() {
            out.push('\n');
            out.push_str(&stack);
        }
    }
    if out.is_empty() {
        out.push_str("an exception without a text");
    }
    out
}

/// Writes an error of `at`, a Phase or a part of the script, to the guest
/// log, when the Plugin holds `log.write`.
fn report(at: &CStr, what: impl Display) {
    let _ = ruralz_pdk::log(Level::Error, &format!("{}: {what}", at.to_string_lossy()));
}

/// Reports an error of `at` and traps.
fn fail(at: &CStr, what: &str) -> ! {
    report(at, what);
    trap()
}

/// Ends the instance.
fn trap() -> ! {
    std::arch::wasm32::unreachable()
}

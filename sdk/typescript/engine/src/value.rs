// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! JavaScript values, over the C API of QuickJS-ng.

use std::ffi::{CStr, c_char, c_int};
use std::mem::ManuallyDrop;
use std::ops::Deref;
use std::{slice, str};

use rquickjs_sys as qjs;

/// An exception is pending in the context.
pub struct Thrown;

/// The context the script runs in.
#[derive(Clone, Copy)]
pub struct Context(pub *mut qjs::JSContext);

impl Context {
    /// Takes over the reference `raw`, or tells that it stands for the
    /// exception now pending.
    pub fn own(self, raw: qjs::JSValue) -> Result<Value, Thrown> {
        if unsafe { qjs::JS_IsException(raw) } {
            return Err(Thrown);
        }
        Ok(Value { cx: self, raw })
    }

    /// Returns a new reference to `raw`, which the caller does not own.
    pub fn share(self, raw: qjs::JSValue) -> Value {
        Value {
            cx: self,
            raw: unsafe { qjs::JS_DupValue(self.0, raw) },
        }
    }

    /// Returns `undefined`.
    pub fn undefined(self) -> Value {
        Value {
            cx: self,
            raw: qjs::JS_UNDEFINED,
        }
    }

    /// Returns a boolean.
    pub fn boolean(self, b: bool) -> Value {
        Value {
            cx: self,
            raw: if b { qjs::JS_TRUE } else { qjs::JS_FALSE },
        }
    }

    /// Returns a number.
    pub fn number(self, n: i32) -> Value {
        Value {
            cx: self,
            raw: qjs::JS_MKVAL(qjs::JS_TAG_INT, n),
        }
    }

    /// Returns a bigint.
    pub fn bigint(self, n: i64) -> Result<Value, Thrown> {
        self.own(unsafe { qjs::JS_NewBigInt64(self.0, n) })
    }

    /// Returns the text of `b`, UTF-8 whose invalid sequences become U+FFFD.
    pub fn string(self, b: &[u8]) -> Result<Value, Thrown> {
        // The engine's own decoder lets an encoded surrogate through. The
        // check comes first since it takes far fewer steps than the repair.
        let repaired;
        let b = match str::from_utf8(b) {
            Ok(_) => b,
            Err(_) => {
                repaired = String::from_utf8_lossy(b);
                repaired.as_bytes()
            }
        };
        self.own(unsafe { qjs::JS_NewStringLen(self.0, b.as_ptr().cast(), b.len() as _) })
    }

    /// Returns a new `Uint8Array` that holds a copy of `b`.
    pub fn bytes(self, b: &[u8]) -> Result<Value, Thrown> {
        self.own(unsafe { qjs::JS_NewUint8ArrayCopy(self.0, b.as_ptr(), b.len() as _) })
    }

    /// Returns a new object.
    pub fn object(self) -> Result<Value, Thrown> {
        self.own(unsafe { qjs::JS_NewObject(self.0) })
    }

    /// Returns a new array.
    pub fn array(self) -> Result<Value, Thrown> {
        self.own(unsafe { qjs::JS_NewArray(self.0) })
    }

    /// Takes the pending exception.
    pub fn exception(self) -> Value {
        Value {
            cx: self,
            raw: unsafe { qjs::JS_GetException(self.0) },
        }
    }

    /// Throws `v`.
    pub fn throw(self, v: Value) -> Thrown {
        unsafe { qjs::JS_Throw(self.0, v.into_raw()) };
        Thrown
    }

    /// Throws a `TypeError`.
    pub fn type_error(self, msg: &CStr) -> Thrown {
        unsafe { qjs::JS_ThrowTypeError(self.0, c"%s".as_ptr(), msg.as_ptr()) };
        Thrown
    }

    /// Throws a `RangeError`.
    pub fn range_error(self, msg: &CStr) -> Thrown {
        unsafe { qjs::JS_ThrowRangeError(self.0, c"%s".as_ptr(), msg.as_ptr()) };
        Thrown
    }
}

/// One reference to a JavaScript value, released when dropped.
pub struct Value {
    cx: Context,
    raw: qjs::JSValue,
}

impl Clone for Value {
    fn clone(&self) -> Self {
        self.cx.share(self.raw)
    }
}

impl Drop for Value {
    fn drop(&mut self) {
        unsafe { qjs::JS_FreeValue(self.cx.0, self.raw) };
    }
}

impl Value {
    /// Takes over the reference `raw`, which stands for no exception.
    pub fn of(cx: Context, raw: qjs::JSValue) -> Self {
        Value { cx, raw }
    }

    /// Returns the context the value lives in.
    pub fn context(&self) -> Context {
        self.cx
    }

    /// Returns the value for a call that does not keep it.
    pub fn raw(&self) -> qjs::JSValue {
        self.raw
    }

    /// Hands the reference over to the engine.
    pub fn into_raw(self) -> qjs::JSValue {
        ManuallyDrop::new(self).raw
    }

    /// Reports whether the value is `false`.
    pub fn is_false(&self) -> bool {
        unsafe { qjs::JS_IsBool(self.raw) && !qjs::JS_VALUE_GET_BOOL(self.raw) }
    }

    /// Reports whether the value is `null`.
    pub fn is_null(&self) -> bool {
        unsafe { qjs::JS_IsNull(self.raw) }
    }

    /// Reports whether the value is `undefined`.
    pub fn is_undefined(&self) -> bool {
        unsafe { qjs::JS_IsUndefined(self.raw) }
    }

    /// Reports whether the value is a function.
    pub fn is_function(&self) -> bool {
        unsafe { qjs::JS_IsFunction(self.cx.0, self.raw) }
    }

    /// Reports whether the value is a promise.
    pub fn is_promise(&self) -> bool {
        unsafe { qjs::JS_IsPromise(self.raw) }
    }

    /// Reports whether the value is an `Error`.
    pub fn is_error(&self) -> bool {
        unsafe { qjs::JS_IsError(self.raw) }
    }

    /// Reports whether the value is an instance of the class `of`.
    pub fn is_instance(&self, of: &Value) -> bool {
        match unsafe { qjs::JS_IsInstanceOf(self.cx.0, self.raw, of.raw) } {
            r if r < 0 => {
                drop(self.cx.exception());
                false
            }
            r => r != 0,
        }
    }

    /// Returns the integer a number holds, None for any other value.
    pub fn integer(&self) -> Option<i64> {
        integer(self.raw)
    }

    /// Returns the property `name`.
    pub fn get(&self, name: &CStr) -> Result<Value, Thrown> {
        self.cx
            .own(unsafe { qjs::JS_GetPropertyStr(self.cx.0, self.raw, name.as_ptr()) })
    }

    /// Defines the property `name` as `v`.
    pub fn define(&self, name: &CStr, v: Value) -> Result<(), Thrown> {
        self.defined(unsafe {
            qjs::JS_DefinePropertyValueStr(
                self.cx.0,
                self.raw,
                name.as_ptr(),
                v.into_raw(),
                qjs::JS_PROP_C_W_E as c_int,
            )
        })
    }

    /// Defines the element `i` as `v`.
    pub fn define_element(&self, i: u32, v: Value) -> Result<(), Thrown> {
        self.defined(unsafe {
            qjs::JS_DefinePropertyValueUint32(
                self.cx.0,
                self.raw,
                i,
                v.into_raw(),
                qjs::JS_PROP_C_W_E as c_int,
            )
        })
    }

    fn defined(&self, r: c_int) -> Result<(), Thrown> {
        if r < 0 { Err(Thrown) } else { Ok(()) }
    }

    /// Calls the function with `args`, and `this` undefined.
    pub fn call(&self, args: &[Value]) -> Result<Value, Thrown> {
        let mut raw = Vec::with_capacity(args.len());
        raw.extend(args.iter().map(Value::raw));
        self.cx.own(unsafe {
            qjs::JS_Call(
                self.cx.0,
                self.raw,
                qjs::JS_UNDEFINED,
                raw.len() as c_int,
                raw.as_mut_ptr(),
            )
        })
    }

    /// Constructs an instance of the class with `args`.
    pub fn construct(&self, args: &[Value]) -> Result<Value, Thrown> {
        let mut raw = Vec::with_capacity(args.len());
        raw.extend(args.iter().map(Value::raw));
        self.cx.own(unsafe {
            qjs::JS_CallConstructor(self.cx.0, self.raw, raw.len() as c_int, raw.as_mut_ptr())
        })
    }

    /// Returns the value converted to text.
    pub fn text(&self) -> Result<Text, Thrown> {
        text(self.cx, self.raw)
    }
}

/// Returns the integer the number `raw` holds, None for any other value.
pub fn integer(raw: qjs::JSValue) -> Option<i64> {
    // The bounds of i64 as doubles: the upper one is the first past it.
    const FROM: f64 = i64::MIN as f64;
    const TO: f64 = -FROM;
    unsafe {
        if qjs::JS_IsInt(raw) {
            return Some(i64::from(qjs::JS_VALUE_GET_INT(raw)));
        }
        if !qjs::JS_IsNumber(raw) {
            return None;
        }
        let d = qjs::JS_VALUE_GET_FLOAT64(raw);
        ((FROM..TO).contains(&d) && (d as i64) as f64 == d).then_some(d as i64)
    }
}

/// Returns `raw` converted to text.
pub fn text(cx: Context, raw: qjs::JSValue) -> Result<Text, Thrown> {
    let mut len: qjs::size_t = 0;
    let p = unsafe { qjs::JS_ToCStringLen2(cx.0, &mut len, raw, false) };
    if p.is_null() {
        return Err(Thrown);
    }
    let mut t = Text {
        cx,
        shared: p,
        len: len as usize,
        own: Vec::new(),
    };
    if str::from_utf8(t.as_bytes()).is_err() {
        t.own = without_surrogates(t.as_bytes());
    }
    Ok(t)
}

/// The UTF-8 of a JavaScript string, each lone surrogate, which UTF-8 has no
/// bytes for, replaced by U+FFFD.
pub struct Text {
    cx: Context,
    shared: *const c_char,
    len: usize,
    /// The text when it had a lone surrogate.
    own: Vec<u8>,
}

impl Text {
    fn as_bytes(&self) -> &[u8] {
        if self.own.is_empty() {
            unsafe { slice::from_raw_parts(self.shared.cast(), self.len) }
        } else {
            &self.own
        }
    }
}

impl Deref for Text {
    type Target = str;

    fn deref(&self) -> &str {
        // The engine writes the encoding of UTF-16, which is UTF-8 but for
        // the surrogates `text` replaced.
        unsafe { str::from_utf8_unchecked(self.as_bytes()) }
    }
}

impl Drop for Text {
    fn drop(&mut self) {
        unsafe { qjs::JS_FreeCString(self.cx.0, self.shared) };
    }
}

/// Replaces each surrogate in `b`, three bytes from `ED A0 80` to
/// `ED BF BF`, by U+FFFD.
fn without_surrogates(b: &[u8]) -> Vec<u8> {
    let mut out = b.to_vec();
    let mut i = 0;
    while i + 2 < out.len() {
        if out[i] == 0xed && out[i + 1] >= 0xa0 {
            out[i..i + 3].copy_from_slice("\u{fffd}".as_bytes());
            i += 2;
        }
        i += 1;
    }
    out
}

/// Bytes a script passed, as a `Uint8Array` or as the UTF-8 of a string.
pub enum Data {
    /// A string.
    Text(Text),
    /// The memory of an array, which nothing changes while a Host Function
    /// runs.
    View(*const u8, usize),
}

impl Deref for Data {
    type Target = [u8];

    fn deref(&self) -> &[u8] {
        match self {
            Data::Text(t) => t.as_bytes(),
            Data::View(_, 0) => &[],
            Data::View(p, n) => unsafe { slice::from_raw_parts(*p, *n) },
        }
    }
}

/// Returns the memory of the `Uint8Array` `raw`, None for another value.
pub fn view(cx: Context, raw: qjs::JSValue) -> Result<Option<Data>, Thrown> {
    const UINT8: c_int = qjs::JSTypedArrayEnum_JS_TYPED_ARRAY_UINT8 as c_int;
    if unsafe { qjs::JS_GetTypedArrayType(raw) } != UINT8 {
        return Ok(None);
    }
    let mut len: qjs::size_t = 0;
    let p = unsafe { qjs::JS_GetUint8Array(cx.0, &mut len, raw) };
    if p.is_null() && unsafe { qjs::JS_HasException(cx.0) } {
        return Err(Thrown);
    }
    Ok(Some(Data::View(p, len as usize)))
}

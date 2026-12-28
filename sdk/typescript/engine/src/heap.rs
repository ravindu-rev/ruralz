// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The one heap of the engine, which serves Rust, JavaScript and the C
//! library alike and zeroes every block before it is freed: a string or buffer
//! that held host data leaves no copy in linear memory once nothing refers to
//! it (docs/architecture/05-wasm-plugin-system.md "SDK matrix").
//!
//! Its blocks come from the allocator of Rust's standard library, and malloc
//! and its kin below take the place of wasi-libc's, whose public domain
//! dedication, CC0-1.0, is not on the list of licenses a PDK may ship under
//! (docs/engineering/01-tech-stack-and-libraries.md "License rules"). Whatever
//! would still link that one defines malloc twice, which fails the build.

use std::alloc::{GlobalAlloc, Layout, System};
use std::cell::Cell;
use std::ffi::c_void;
use std::ptr;

use rquickjs_sys as qjs;

use crate::local::Local;

unsafe extern "C" {
    // Compiled apart from its callers, so no optimizer drops the zeroing of
    // a block that is about to be freed.
    fn explicit_bzero(p: *mut c_void, n: usize);
}

/// Whether an allocation of the script failed since [`take_refused`].
static REFUSED: Local<Cell<bool>> = Local(Cell::new(false));

/// Reports whether an allocation of the script failed since the last call,
/// and clears the record.
pub fn take_refused() -> bool {
    REFUSED.0.replace(false)
}

/// Rust's global allocator.
struct Heap;

#[global_allocator]
static HEAP: Heap = Heap;

unsafe impl GlobalAlloc for Heap {
    unsafe fn alloc(&self, l: Layout) -> *mut u8 {
        unsafe { System.alloc(l) }
    }

    unsafe fn alloc_zeroed(&self, l: Layout) -> *mut u8 {
        unsafe { System.alloc_zeroed(l) }
    }

    unsafe fn dealloc(&self, p: *mut u8, l: Layout) {
        unsafe {
            explicit_bzero(p.cast(), l.size());
            System.dealloc(p, l);
        }
    }
}

/// What starts a block of C, which does not say how large a block is that it
/// frees: the size it asked for, and the alignment of what follows.
#[repr(C, align(8))]
struct Header {
    size: usize,
}

/// The size of a [`Header`].
const HEADER: usize = size_of::<Header>();

/// The layout of the block that holds `n` bytes for C, None past the largest.
fn layout(n: usize) -> Option<Layout> {
    Layout::from_size_align(n.checked_add(HEADER)?, align_of::<Header>()).ok()
}

/// Makes `block` a block of `n` bytes for C and returns where they start.
unsafe fn give(block: *mut u8, n: usize) -> *mut c_void {
    if block.is_null() {
        return ptr::null_mut();
    }
    unsafe {
        block.cast::<Header>().write(Header { size: n });
        block.add(HEADER).cast()
    }
}

/// The header of the block of C at `p`.
unsafe fn header(p: *mut c_void) -> *mut Header {
    unsafe { p.byte_sub(HEADER).cast() }
}

/// Allocates `n` bytes for C.
#[unsafe(no_mangle)]
unsafe extern "C" fn malloc(n: usize) -> *mut c_void {
    match layout(n) {
        Some(l) => unsafe { give(System.alloc(l), n) },
        None => ptr::null_mut(),
    }
}

/// Allocates `count` times `n` zeroed bytes for C.
#[unsafe(no_mangle)]
unsafe extern "C" fn calloc(count: usize, n: usize) -> *mut c_void {
    let Some(n) = count.checked_mul(n) else {
        return ptr::null_mut();
    };
    match layout(n) {
        Some(l) => unsafe { give(System.alloc_zeroed(l), n) },
        None => ptr::null_mut(),
    }
}

/// Zeroes and frees the block of C at `p`.
#[unsafe(no_mangle)]
unsafe extern "C" fn free(p: *mut c_void) {
    if p.is_null() {
        return;
    }
    unsafe {
        let block = header(p);
        let n = (*block).size;
        explicit_bzero(p, n);
        System.dealloc(
            block.cast(),
            Layout::from_size_align_unchecked(n + HEADER, align_of::<Header>()),
        );
    }
}

/// Resizes the block of C at `p` to `n` bytes: it shrinks in place with its
/// tail zeroed, and grows by a move that zeroes the block it leaves, which the
/// allocator would free as it is.
#[unsafe(no_mangle)]
unsafe extern "C" fn realloc(p: *mut c_void, n: usize) -> *mut c_void {
    unsafe {
        if p.is_null() {
            return malloc(n);
        }
        let block = header(p);
        let old = (*block).size;
        if n > old {
            let to = malloc(n);
            if !to.is_null() {
                ptr::copy_nonoverlapping(p.cast::<u8>(), to.cast::<u8>(), old);
                free(p);
            }
            return to;
        }
        explicit_bzero(p.byte_add(n), old - n);
        let l = Layout::from_size_align_unchecked(old + HEADER, align_of::<Header>());
        give(System.realloc(block.cast(), l, n + HEADER), n)
    }
}

/// The allocator of the JavaScript engine.
pub static JS_HEAP: qjs::JSMallocFunctions = qjs::JSMallocFunctions {
    js_calloc: Some(js_calloc),
    js_malloc: Some(js_malloc),
    js_free: Some(js_free),
    js_realloc: Some(js_realloc),
    js_malloc_usable_size: Some(js_malloc_usable_size),
};

/// Records a failed allocation of the script.
fn checked(p: *mut c_void) -> *mut c_void {
    if p.is_null() {
        REFUSED.0.set(true);
    }
    p
}

unsafe extern "C" fn js_calloc(_: *mut c_void, count: qjs::size_t, n: qjs::size_t) -> *mut c_void {
    checked(unsafe { calloc(count as usize, n as usize) })
}

unsafe extern "C" fn js_malloc(_: *mut c_void, n: qjs::size_t) -> *mut c_void {
    checked(unsafe { malloc(n as usize) })
}

unsafe extern "C" fn js_free(_: *mut c_void, p: *mut c_void) {
    unsafe { free(p) }
}

unsafe extern "C" fn js_realloc(_: *mut c_void, p: *mut c_void, n: qjs::size_t) -> *mut c_void {
    checked(unsafe { realloc(p, n as usize) })
}

unsafe extern "C" fn js_malloc_usable_size(p: *const c_void) -> qjs::size_t {
    if p.is_null() {
        return 0;
    }
    unsafe { (*header(p.cast_mut())).size as qjs::size_t }
}

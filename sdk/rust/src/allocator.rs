// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! A global allocator for targets without `std`, such as `wasm32v1-none`
//! (feature `allocator`): blocks of 16 bytes to 32 KiB come in power-of-two
//! size classes, each with its own free list, carved from memory grown a
//! page at a time; larger blocks are whole 64 KiB pages with a free list of
//! their own, split to the size asked. A WebAssembly guest runs one thread,
//! so nothing locks. A guest installs it once:
//!
//! ```ignore
//! #[global_allocator]
//! static ALLOCATOR: ruralz_pdk::allocator::Allocator = ruralz_pdk::allocator::Allocator::new();
//! ```

#[cfg(target_arch = "wasm32")]
use core::alloc::GlobalAlloc;
use core::alloc::Layout;
#[cfg(target_arch = "wasm32")]
use core::cell::UnsafeCell;
use core::ptr;

/// The WebAssembly page.
const PAGE: usize = 65536;
/// The smallest size class.
const MIN_CLASS: usize = 16;
/// The number of size classes, 16 bytes to 32 KiB.
const CLASSES: usize = 12;
/// The largest size class.
const MAX_SMALL: usize = MIN_CLASS << (CLASSES - 1);

/// Where pages come from: `memory.grow` in a guest, a buffer in tests.
pub(crate) trait Memory {
    /// Grows by `pages` and returns the address of the first new page.
    fn grow(&mut self, pages: usize) -> Option<usize>;
}

/// A free large block: its page count and the next one.
struct Large {
    pages: usize,
    next: *mut Large,
}

/// The allocator's state over memory `M`.
pub(crate) struct Heap<M> {
    memory: M,
    free: [*mut u8; CLASSES],
    bump: usize,
    end: usize,
    large: *mut Large,
}

/// The size class of a block of `size` bytes, None above 32 KiB.
fn class(size: usize) -> Option<usize> {
    let s = size.max(MIN_CLASS).checked_next_power_of_two()?;
    if s > MAX_SMALL {
        None
    } else {
        Some(s.trailing_zeros() as usize - MIN_CLASS.trailing_zeros() as usize)
    }
}

/// The pages a block of `size` bytes takes.
fn pages(size: usize) -> usize {
    size.div_ceil(PAGE).max(1)
}

impl<M: Memory> Heap<M> {
    pub(crate) const fn new(memory: M) -> Self {
        Heap {
            memory,
            free: [ptr::null_mut(); CLASSES],
            bump: 0,
            end: 0,
            large: ptr::null_mut(),
        }
    }

    /// Allocates `l`; null when memory runs out or the alignment passes a
    /// page.
    pub(crate) unsafe fn alloc(&mut self, l: Layout) -> *mut u8 {
        if l.align() > PAGE {
            return ptr::null_mut();
        }
        match class(l.size().max(l.align())) {
            Some(c) => unsafe { self.alloc_small(c) },
            None => unsafe { self.alloc_large(pages(l.size())) },
        }
    }

    /// Frees `p`, allocated with `l`.
    pub(crate) unsafe fn dealloc(&mut self, p: *mut u8, l: Layout) {
        match class(l.size().max(l.align())) {
            Some(c) => unsafe {
                p.cast::<*mut u8>().write(self.free[c]);
                self.free[c] = p;
            },
            None => unsafe { self.free_large(p, pages(l.size())) },
        }
    }

    unsafe fn alloc_small(&mut self, c: usize) -> *mut u8 {
        let head = self.free[c];
        if !head.is_null() {
            self.free[c] = unsafe { head.cast::<*mut u8>().read() };
            return head;
        }
        let size = MIN_CLASS << c;
        let mut start = self.bump.next_multiple_of(size);
        if self.end == 0 || start + size > self.end {
            let Some(base) = self.memory.grow(1) else {
                return ptr::null_mut();
            };
            if base != self.end {
                // Memory someone else grew lies between: start a new region.
                self.bump = base;
            }
            self.end = base + PAGE;
            start = self.bump.next_multiple_of(size);
        }
        self.bump = start + size;
        start as *mut u8
    }

    unsafe fn alloc_large(&mut self, n: usize) -> *mut u8 {
        let mut prev: *mut *mut Large = &mut self.large;
        unsafe {
            while !(*prev).is_null() {
                let b = *prev;
                if (*b).pages >= n {
                    *prev = (*b).next;
                    if (*b).pages > n {
                        self.free_large(b.cast::<u8>().add(n * PAGE), (*b).pages - n);
                    }
                    return b.cast();
                }
                prev = &mut (*b).next;
            }
        }
        match self.memory.grow(n) {
            Some(base) => base as *mut u8,
            None => ptr::null_mut(),
        }
    }

    unsafe fn free_large(&mut self, p: *mut u8, n: usize) {
        let b = p.cast::<Large>();
        unsafe {
            b.write(Large {
                pages: n,
                next: self.large,
            })
        };
        self.large = b;
    }
}

/// The page source of a guest: `memory.grow` on memory 0.
#[cfg(target_arch = "wasm32")]
pub struct WasmMemory;

#[cfg(target_arch = "wasm32")]
impl Memory for WasmMemory {
    fn grow(&mut self, pages: usize) -> Option<usize> {
        let prev = core::arch::wasm32::memory_grow(0, pages);
        if prev == usize::MAX {
            None
        } else {
            Some(prev * PAGE)
        }
    }
}

/// The global allocator of a guest without `std`.
#[cfg(target_arch = "wasm32")]
pub struct Allocator {
    heap: UnsafeCell<Heap<WasmMemory>>,
}

// A WebAssembly guest runs one thread.
#[cfg(target_arch = "wasm32")]
unsafe impl Sync for Allocator {}

#[cfg(target_arch = "wasm32")]
impl Allocator {
    /// A new allocator, for a `#[global_allocator]` static.
    pub const fn new() -> Self {
        Allocator {
            heap: UnsafeCell::new(Heap::new(WasmMemory)),
        }
    }
}

#[cfg(target_arch = "wasm32")]
impl Default for Allocator {
    fn default() -> Self {
        Self::new()
    }
}

#[cfg(target_arch = "wasm32")]
unsafe impl GlobalAlloc for Allocator {
    unsafe fn alloc(&self, l: Layout) -> *mut u8 {
        unsafe { (*self.heap.get()).alloc(l) }
    }

    unsafe fn dealloc(&self, p: *mut u8, l: Layout) {
        unsafe { (*self.heap.get()).dealloc(p, l) }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::alloc::{alloc as host_alloc, dealloc as host_dealloc};
    use std::vec::Vec;

    /// Pages from one page-aligned host buffer, growing upward.
    struct TestMemory {
        base: *mut u8,
        used: usize,
        cap: usize,
    }

    impl TestMemory {
        fn new(pages: usize) -> Self {
            let base = unsafe { host_alloc(Layout::from_size_align(pages * PAGE, PAGE).unwrap()) };
            TestMemory {
                base,
                used: 0,
                cap: pages,
            }
        }
    }

    impl Drop for TestMemory {
        fn drop(&mut self) {
            unsafe {
                host_dealloc(
                    self.base,
                    Layout::from_size_align(self.cap * PAGE, PAGE).unwrap(),
                )
            }
        }
    }

    impl Memory for TestMemory {
        fn grow(&mut self, pages: usize) -> Option<usize> {
            if self.used + pages > self.cap {
                return None;
            }
            let p = self.base as usize + self.used * PAGE;
            self.used += pages;
            Some(p)
        }
    }

    fn layout(size: usize, align: usize) -> Layout {
        Layout::from_size_align(size, align).unwrap()
    }

    #[test]
    fn classes() {
        assert_eq!(class(1), Some(0));
        assert_eq!(class(16), Some(0));
        assert_eq!(class(17), Some(1));
        assert_eq!(class(32768), Some(11));
        assert_eq!(class(32769), None);
    }

    #[test]
    fn small_blocks_are_aligned_distinct_and_reused() {
        let mut h = Heap::new(TestMemory::new(8));
        let mut ps = Vec::new();
        for size in [1, 16, 24, 100, 4096, 32768] {
            let l = layout(size, 8);
            let p = unsafe { h.alloc(l) };
            assert!(!p.is_null());
            assert_eq!(
                p as usize % size.max(16).next_power_of_two(),
                0,
                "size {size}"
            );
            unsafe { ptr::write_bytes(p, 0xab, size) };
            ps.push((p, l));
        }
        for (i, a) in ps.iter().enumerate() {
            for b in &ps[i + 1..] {
                assert_ne!(a.0, b.0);
            }
        }
        let (p, l) = ps[3];
        unsafe { h.dealloc(p, l) };
        assert_eq!(
            unsafe { h.alloc(l) },
            p,
            "a freed block of the class is reused first"
        );
    }

    #[test]
    fn large_blocks_split_and_reuse() {
        let mut h = Heap::new(TestMemory::new(16));
        let big = layout(3 * PAGE, 8);
        let p = unsafe { h.alloc(big) };
        assert!(!p.is_null());
        unsafe { h.dealloc(p, big) };
        let one = layout(PAGE, 8);
        let q = unsafe { h.alloc(one) };
        assert_eq!(q, p, "the freed large block serves a smaller one");
        let r = unsafe { h.alloc(layout(2 * PAGE, 8)) };
        assert_eq!(r as usize, p as usize + PAGE, "and its remainder the next");
    }

    #[test]
    fn out_of_memory_is_null() {
        let mut h = Heap::new(TestMemory::new(2));
        assert!(unsafe { h.alloc(layout(4 * PAGE, 8)) }.is_null());
        assert!(
            unsafe { h.alloc(layout(8, 2 * PAGE)) }.is_null(),
            "an alignment past a page"
        );
    }
}

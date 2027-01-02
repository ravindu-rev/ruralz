// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// The native part of the C# PDK, which Ruralz.Pdk.targets compiles into every
// module: the exports of Plugin ABI v1 that need no .NET runtime
// (docs/architecture/05-wasm-plugin-system.md "Contract"), and what the package
// can not say in C#.

#include <malloc.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <wasi/wasip2.h>

// The bytes before every rz_alloc buffer that hold its length, as many as keep
// the buffer aligned as malloc aligns it.
#define HEADER 16

// The most pages a memory of 32-bit WebAssembly can have.
#define MAX_PAGES 65536

__attribute__((export_name("rz_abi_version"))) int32_t ruralz_pdk_abi_version(void) { return 1; }

// Returns a new buffer of n bytes, which the guest keeps until rz_free; 0 when n
// is negative or memory runs out.
__attribute__((export_name("rz_alloc"))) char* ruralz_pdk_alloc(int32_t n) {
  if (n < 0) {
    return NULL;
  }
  char* base = calloc(1, HEADER + (size_t)n);
  if (base == NULL) {
    return NULL;
  }
  memcpy(base, &n, sizeof n);
  return base + HEADER;
}

// Zeroes and frees the rz_alloc buffer at p, which held host data such as the
// config and its secrets.
__attribute__((export_name("rz_free"))) void ruralz_pdk_free(char* p) {
  if (p == NULL) {
    return;
  }
  char* base = p - HEADER;
  int32_t n;
  memcpy(&n, base, sizeof n);
  explicit_bzero(p, (size_t)n);
  free(base);
}

// Zeroes l bytes at p, also where nothing reads them again.
void ruralz_pdk_zero(char* p, size_t l) { explicit_bzero(p, l); }

// Writes l bytes at p as one line of the guest log, at the level error. It asks
// WASI for the standard error stream itself: the C library keeps its open files on
// the heap, which is full or overwritten where the line matters most.
void ruralz_pdk_report(const char* p, int32_t l) {
  wasip2_list_u8_t line = {(uint8_t*)p, (size_t)l};
  streams_stream_error_t error;
  (void)streams_method_output_stream_blocking_write_and_flush(streams_borrow_output_stream(stderr_get_stderr()), &line, &error);
}

// Traps, which discards the instance.
_Noreturn void ruralz_pdk_trap(void) { __builtin_trap(); }

// Traps as a guest that reached its memory limit: the host tells such a trap by
// the grow it refused before it in the same call, so this one asks for the whole
// address space.
_Noreturn void ruralz_pdk_out_of_memory(void) {
  static const char line[] = "out of memory";
  ruralz_pdk_report(line, sizeof line - 1);
  (void)__builtin_wasm_memory_grow(0, MAX_PAGES - __builtin_wasm_memory_size(0));
  __builtin_trap();
}

// The code of .NET keeps its references on a stack of its own: 1 MiB on the heap of
// malloc, which grows upwards and whose end neither the compiler nor the runtime
// checks. A recursion that goes past it would write over what lies behind, return,
// and go on with what it then finds there. So the last bytes of the stack hold a
// mark. A method writes all of its references before it calls another one, so a
// stack that went past its end has changed the mark, and the instance traps before
// anything that it did since then reaches the host. The linker option --wrap puts
// the functions below around those that the runtime has between C# and everything
// else: the first entry into C# sets the mark, and each call out of C#, that of a
// Host Function included, and each return to the host checks it.
#define MARK UINT64_C(0xa5c3e1f096d2b487)
#define MARK_WORDS 32

static uint64_t* mark;

void* RhpGetCurrentThreadShadowStackBottom(void* shadowStack);

static void mark_stack(void) {
  if (mark != NULL) {
    return;
  }
  char* stack = RhpGetCurrentThreadShadowStackBottom(NULL);
  uintptr_t end = (uintptr_t)stack + malloc_usable_size(stack);
  mark = (uint64_t*)(end - end % sizeof *mark) - MARK_WORDS;
  for (int i = 0; i < MARK_WORDS; i++) {
    mark[i] = MARK;
  }
}

static void check_stack(void) {
  uint64_t changed = 0;
  for (int i = 0; i < MARK_WORDS; i++) {
    changed |= mark[i] ^ MARK;
  }
  if (changed != 0) {
    static const char line[] = "stack overflow";
    ruralz_pdk_report(line, sizeof line - 1);
    __builtin_trap();
  }
}

// The entry into a C# method that native code or the host calls. The one that
// enters a method with a handler for exceptions sets that up as well.
void* __real_RhpReversePInvoke(size_t alignment);

void* __wrap_RhpReversePInvoke(size_t alignment) {
  void* shadowStack = __real_RhpReversePInvoke(alignment);
  mark_stack();
  return shadowStack;
}

void* __real_RhpReversePInvokeAndPushSparseVirtualUnwindFrame(size_t alignment, void* table, size_t index);

void* __wrap_RhpReversePInvokeAndPushSparseVirtualUnwindFrame(size_t alignment, void* table, size_t index) {
  void* shadowStack = __real_RhpReversePInvokeAndPushSparseVirtualUnwindFrame(alignment, table, index);
  mark_stack();
  return shadowStack;
}

// The return from such a method.
void __real_RhpReversePInvokeReturn(void* frame);

void __wrap_RhpReversePInvokeReturn(void* frame) {
  check_stack();
  __real_RhpReversePInvokeReturn(frame);
}

void __real_RhpReversePInvokeReturnAndPopSparseVirtualUnwindFrame(void* frame);

void __wrap_RhpReversePInvokeReturnAndPopSparseVirtualUnwindFrame(void* frame) {
  check_stack();
  __real_RhpReversePInvokeReturnAndPopSparseVirtualUnwindFrame(frame);
}

// The call of a native function or a Host Function from C#.
void __real_RhpPInvoke(void* shadowStack);

void __wrap_RhpPInvoke(void* shadowStack) {
  check_stack();
  __real_RhpPInvoke(shadowStack);
}

// The .NET runtime calls this function where an allocation fails, and it throws
// an OutOfMemoryException, for which it allocates again. A heap that has no room
// for that either would let the two call each other without end: the linker
// option --wrap puts this function between them, which ends the call instead.
void __real_RhExceptionHandling_FailedAllocation(void* shadowStack, void* type, bool overflow);

void __wrap_RhExceptionHandling_FailedAllocation(void* shadowStack, void* type, bool overflow) {
  static bool failing;
  // A size that no array can have is an error of the caller, not of the heap.
  if (overflow) {
    __real_RhExceptionHandling_FailedAllocation(shadowStack, type, overflow);
    return;
  }
  if (failing) {
    ruralz_pdk_out_of_memory();
  }
  failing = true;
  __real_RhExceptionHandling_FailedAllocation(shadowStack, type, overflow);
  failing = false;
}

// The runtime takes the seeds of its hash tables from the function that gives
// Random and Guid.NewGuid their bytes. This one tells them apart: a seed needs
// no randomness, for which WASI has a function of its own, so a Plugin without
// the Capability random.read has hash tables and no Random that always says the
// same. A seed is what the runtime asks for while seeding is set, and any 8
// bytes or fewer, where Random and Guid take 16.
static bool seeding;

void ruralz_pdk_seeding(int32_t on) { seeding = on != 0; }

void __real_SystemNative_GetNonCryptographicallySecureRandomBytes(uint8_t* p, int32_t n);

void __wrap_SystemNative_GetNonCryptographicallySecureRandomBytes(uint8_t* p, int32_t n) {
  if (!seeding && n > 8) {
    __real_SystemNative_GetNonCryptographicallySecureRandomBytes(p, n);
    return;
  }
  wasip2_tuple2_u64_u64_t seed;
  for (int32_t at = 0; at < n; at += (int32_t)sizeof seed) {
    random_insecure_seed_insecure_seed(&seed);
    memcpy(p + at, &seed, (size_t)(n - at) < sizeof seed ? (size_t)(n - at) : sizeof seed);
  }
}

// The garbage collector times itself: it reads the clock several times in a
// collection, and a call that makes much garbage has many of them. With the
// clock of the host each reading would be a call of a Host Function, of which a
// call of a Phase may make 1,000. The collector only tunes itself by the time,
// so it gets a counter that moves on by a millisecond at each reading, and the
// calls of Host Functions are left to the Plugin.
static int64_t collector_clock;

int64_t __wrap__ZN15GCToOSInterface23QueryPerformanceCounterEv(void) { return collector_clock += 1000000; }

uint64_t __wrap__ZN15GCToOSInterface24GetLowPrecisionTimeStampEv(void) { return (uint64_t)collector_clock / 1000000; }

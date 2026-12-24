// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build wasm

package pdk

// The four exports Plugin ABI v1 requires
// (docs/architecture/05-wasm-plugin-system.md "Contract"); a wasm32
// uintptr is the ABI's i32 pointer. The host calls them as Wasm exports,
// which the unused linter does not see.

//go:wasmexport rz_abi_version
func rzABIVersion() int32 { return 1 } //nolint:unused // the host calls it through go:wasmexport

//go:wasmexport rz_alloc
func rzAlloc(n uint32) uintptr { return heap.alloc(n) } //nolint:unused // the host calls it through go:wasmexport

//go:wasmexport rz_free
func rzFree(p uintptr) { heap.free(p) } //nolint:unused // the host calls it through go:wasmexport

//go:wasmexport rz_configure
func rzConfigure(p uintptr, n uint32) int32 { return configureAt(p, n) } //nolint:unused // the host calls it through go:wasmexport

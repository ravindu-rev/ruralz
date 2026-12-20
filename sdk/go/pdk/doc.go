// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package pdk is the Go plugin development kit of Plugin ABI v1,
// ruralz.plugin.v1, for guests that TinyGo builds as WASI reactors
// (tinygo build -target=wasip1 -buildmode=c-shared;
// docs/architecture/05-wasm-plugin-system.md "SDK matrix").
//
// The package exports the four functions the ABI requires: rz_abi_version,
// rz_alloc and rz_free, which hand the host buffers the guest keeps alive
// until it frees them, and rz_configure, which passes the Policy's
// canonical JSON config to the handler SetConfigure registered, as a
// package initializer of the guest does; the host runs the initializers
// once, through the reactor's _initialize, before it calls rz_configure.
// A guest exports one function per Phase it implements, named rz_ and the
// Phase in snake case, taking nothing and returning one of Continue,
// Respond, EndStream or CannotDecide:
//
//	//go:wasmexport rz_on_request_headers
//	func onRequestHeaders() int32 {
//		if v, err := pdk.RequestHeader("x-country"); err == nil && v == "AQ" {
//			_ = pdk.SendResponse(403, []byte("denied"))
//			return pdk.Respond
//		}
//		return pdk.Continue
//	}
//
// Every Host Function has a typed wrapper here. A wrapper returns an
// *Error for the ABI's negative results, which errors.Is matches against
// ErrAbsent and its kin; after a sticky one (ErrPhase, ErrBudget,
// ErrDenied) the host fails the Phase call whatever the guest returns.
// Buffers the package fills with host data for its own use, as output
// buffers of a retried read, are zeroed before they are dropped, and so is
// every rz_alloc buffer at rz_free, which held the config and its secrets.
package pdk

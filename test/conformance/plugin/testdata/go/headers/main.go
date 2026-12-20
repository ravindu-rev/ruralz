// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command headers is the Go PDK's guest without credentials.read: it
// imports only the request header reads, beside the WASI imports of the
// TinyGo runtime, and answers CONTINUE when the authorization header is
// hidden from both, CANNOT_DECIDE when it can read it
// (test/conformance/plugin).
package main

import "github.com/ravindu-rev/ruralz/sdk/go/pdk"

func main() {}

//go:wasmexport rz_on_request_headers
func onRequestHeaders() int32 {
	if _, err := pdk.RequestHeader("authorization"); err == nil {
		return pdk.CannotDecide
	}
	hs, err := pdk.RequestHeaders()
	if err != nil {
		return pdk.CannotDecide
	}
	for _, h := range hs {
		if h.Name == "authorization" {
			return pdk.CannotDecide
		}
	}
	return pdk.Continue
}

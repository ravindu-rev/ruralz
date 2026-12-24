// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command scaffold is the Go PDK's scaffold guest: the Plugin a new
// project starts from, granted WASI's clock.read, random.read and
// log.write, which the TinyGo runtime and the standard library reach
// through fmt, time and crypto/rand (test/conformance/plugin).
package main

import (
	"crypto/rand"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/sdk/go/pdk"
)

func main() {}

//go:wasmexport rz_on_request_headers
func onRequestHeaders() int32 {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return pdk.CannotDecide
	}
	fmt.Printf("scaffold %x at %d\n", b, time.Now().Unix())
	return pdk.Continue
}

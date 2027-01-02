// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Command greeting is a filter of the proxy-wasm ABI for the Go toolchain, written on the
// functions of the ABI alone. It sets x-greeting on a request to the text of its
// configuration, with the x-name of the request in the place of {name}. On the way it
// uses what the runtime of Go needs a host for: the clock and random numbers from its
// start on, a goroutine, the standard output and, with the garbage of each request, the
// collector.
package main

import (
	"fmt"
	"strings"
	"time"
)

// Values of the ABI.
const (
	statusOK            = 0
	actionContinue      = 0
	requestHeaders      = 0
	pluginConfiguration = 7
)

//go:wasmimport env proxy_get_buffer_bytes
func getBufferBytes(buffer, start, size uint32, data, length *uint32) uint32

//go:wasmimport env proxy_get_header_map_value
func getHeader(headers uint32, name string, data, length *uint32) uint32

//go:wasmimport env proxy_replace_header_map_value
func replaceHeader(headers uint32, name, value string) uint32

var (
	// given is the memory that the host has got last, in which its answer is.
	given []byte
	// greeting is the text of the configuration.
	greeting string
)

func main() {}

//go:wasmexport proxy_abi_version_0_2_1
func version() {}

//go:wasmexport proxy_on_memory_allocate
func allocate(size uint32) *byte {
	given = make([]byte, max(size, 1))
	return &given[0]
}

//go:wasmexport proxy_on_configure
func onConfigure(_, size uint32) uint32 {
	var data, length uint32
	if getBufferBytes(pluginConfiguration, 0, size, &data, &length) != statusOK {
		return 0
	}
	greeting = string(given[:length])
	fmt.Println("configured at", time.Now().UTC().Format(time.RFC3339))
	return 1
}

//go:wasmexport proxy_on_request_headers
func onRequestHeaders(_, _, _ uint32) uint32 {
	var data, length uint32
	name := "nobody"
	if getHeader(requestHeaders, "x-name", &data, &length) == statusOK {
		name = string(given[:length])
	}
	text := make(chan string)
	go func() {
		garbage := strings.Repeat(" ", 1<<20)
		text <- strings.TrimSpace(strings.ReplaceAll(greeting, "{name}", name) + garbage)
	}()
	replaceHeader(requestHeaders, "x-greeting", <-text)
	return actionContinue
}

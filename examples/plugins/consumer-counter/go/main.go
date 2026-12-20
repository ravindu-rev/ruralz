// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command consumer-counter is an example Plugin built with the Go PDK and
// TinyGo: it counts each Consumer's requests on a State Store key in a
// window that starts at the Consumer's first request, and answers the
// count in x-consumer-count. In onRequestHeaders it increments the key
// the Consumer's name gives, expiring windowSeconds after it is created,
// and keeps the count in the request's context; in onResponse it sets the
// header. A request without a Consumer, or one the State Store cannot
// count, passes without the header. Its config is {"windowSeconds": <1 to
// 86400, default 60>}; it needs consumer.read, state.write, context.use,
// response.headers.write and log.write, and the TinyGo runtime needs
// clock.read and random.read; an authentication Policy runs before it.
package main

import (
	"encoding/json"
	"strconv"

	"github.com/ravindu-rev/ruralz/sdk/go/abi"
	"github.com/ravindu-rev/ruralz/sdk/go/pdk"
)

// defaultWindow is windowSeconds when the config has none.
const defaultWindow = 60

// countKey is the context key holding the request's count.
const countKey = "count"

// config is the plugin Policy's config.
type config struct {
	WindowSeconds int64 `json:"windowSeconds"`
}

// window is the configured config. A guest instance serves one call at a
// time, and rz_configure runs before any Phase.
var window = config{WindowSeconds: defaultWindow}

func init() { //nolint:gochecknoinits // a Wasm reactor registers its configure handler as it initializes
	pdk.SetConfigure(func(b []byte) error {
		c := config{WindowSeconds: defaultWindow}
		if err := json.Unmarshal(b, &c); err != nil {
			return err
		}
		window = c
		return nil
	})
}

// main is never called: the host calls the Phase exports.
func main() {}

// OnRequestHeaders counts the Consumer's request.
//
//go:wasmexport rz_on_request_headers
func OnRequestHeaders() int32 { //nolint:unparam // the ABI fixes a Phase export's i32 result; this Plugin always continues
	name, err := pdk.ConsumerInfo(abi.ConsumerInfoFieldName)
	if err != nil {
		return pdk.Continue
	}
	n, err := pdk.StateIncr(name, 1, window.WindowSeconds*1000)
	if err != nil {
		return pdk.Continue
	}
	// A count the context cannot hold is not answered.
	_ = pdk.ContextSet(countKey, []byte(strconv.FormatInt(n, 10)))
	return pdk.Continue
}

// OnResponse answers the count.
//
//go:wasmexport rz_on_response
func OnResponse() int32 { //nolint:unparam // the ABI fixes a Phase export's i32 result; this Plugin always continues
	n, err := pdk.ContextGet(countKey)
	if err != nil {
		return pdk.Continue
	}
	if err := pdk.SetResponseHeader("x-consumer-count", string(n)); err != nil {
		_ = pdk.Log(abi.LevelWarn, "consumer-counter: "+err.Error())
	}
	return pdk.Continue
}

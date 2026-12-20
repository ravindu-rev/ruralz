// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command header-rewrite is an example Plugin built with the Go PDK and
// TinyGo: in onRequestHeaders it sets the request header the Policy's
// config names to the config's value, replacing any value the client sent.
// Its config is {"name": <header name>, "value": <header value>}; it needs
// request.headers.write and log.write, and the TinyGo runtime needs
// clock.read and random.read.
package main

import (
	"encoding/json"
	"errors"

	"github.com/ravindu-rev/ruralz/sdk/go/abi"
	"github.com/ravindu-rev/ruralz/sdk/go/pdk"
)

// config is the plugin Policy's config.
type config struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// header is the configured header. A guest instance serves one call at a
// time, and rz_configure runs before any Phase.
var header config

func init() { //nolint:gochecknoinits // a Wasm reactor registers its configure handler as it initializes
	pdk.SetConfigure(func(b []byte) error {
		var c config
		if err := json.Unmarshal(b, &c); err != nil {
			return err
		}
		if c.Name == "" {
			return errors.New("config.name is empty")
		}
		header = c
		return nil
	})
}

// main is never called: the host calls the Phase exports.
func main() {}

// OnRequestHeaders sets the header. A name the host refuses to write, such
// as Host or a framing header, cannot decide, so the Policy's failureMode
// applies.
//
//go:wasmexport rz_on_request_headers
func OnRequestHeaders() int32 {
	if err := pdk.SetRequestHeader(header.Name, header.Value); err != nil {
		_ = pdk.Log(abi.LevelWarn, "header-rewrite: "+err.Error())
		return pdk.CannotDecide
	}
	return pdk.Continue
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command hmac-auth is an example Plugin built with the Go PDK and TinyGo:
// in onRequestBody it verifies the request's HMAC-SHA256 signature with a
// host-held key, so the key never enters guest memory. A client sends
// x-signature-timestamp, the Unix time in seconds, and x-signature, the
// hexadecimal HMAC-SHA256 of "<timestamp>.<body>". A missing, stale or
// wrong signature gets 401. Its config is {"key": <x-ruralz-key HS256
// field with operation hmac>, "toleranceSeconds": <1 to 3600, default
// 300>}; it needs request.headers.read, request.body.read, crypto.use,
// clock.read and response.send, and the TinyGo runtime needs random.read
// and log.write.
package main

import (
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/ravindu-rev/ruralz/sdk/go/pdk"
)

// defaultTolerance is toleranceSeconds when the config has none.
const defaultTolerance = 300

// config is the plugin Policy's config: the key's handle in place of the
// key, and the tolerance.
type config struct {
	Key              pdk.Key `json:"key"`
	ToleranceSeconds int64   `json:"toleranceSeconds"`
}

// verifier is the configured config. A guest instance serves one call at
// a time, and rz_configure runs before any Phase.
var verifier config

func init() { //nolint:gochecknoinits // a Wasm reactor registers its configure handler as it initializes
	pdk.SetConfigure(func(b []byte) error {
		c := config{ToleranceSeconds: defaultTolerance}
		if err := json.Unmarshal(b, &c); err != nil {
			return err
		}
		if c.Key == 0 {
			return errors.New("config.key holds no key handle")
		}
		verifier = c
		return nil
	})
}

// main is never called: the host calls the Phase exports.
func main() {}

// OnRequestBody answers 401 unless the signature verifies.
//
//go:wasmexport rz_on_request_body
func OnRequestBody() int32 {
	if verified() {
		return pdk.Continue
	}
	if err := pdk.SendResponse(401, []byte("invalid request signature\n")); err != nil {
		return pdk.CannotDecide
	}
	return pdk.Respond
}

// verified reports a fresh timestamp and a signature that matches.
func verified() bool {
	ts, err := pdk.RequestHeader("x-signature-timestamp")
	if err != nil {
		return false
	}
	sent, err := pdk.RequestHeader("x-signature")
	if err != nil {
		return false
	}
	at, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	now, err := pdk.ClockNow()
	if err != nil {
		return false
	}
	if skew := now/1e9 - at; skew > verifier.ToleranceSeconds || -skew > verifier.ToleranceSeconds {
		return false
	}
	sig, err := hex.DecodeString(sent)
	if err != nil {
		return false
	}
	body, err := pdk.RequestBody()
	if err != nil {
		return false
	}
	mac, err := verifier.Key.HMAC(append([]byte(ts+"."), body...))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(sig, mac) == 1
}

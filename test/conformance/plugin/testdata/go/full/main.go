// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command full is the Go PDK's conformance guest: every Host Function
// through the PDK, in every Phase, the case a request's x-case header
// names. It reports what it reads as log lines key=value, which the suite
// compares (test/conformance/plugin).
package main

import (
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/sdk/go/abi"
	"github.com/ravindu-rev/ruralz/sdk/go/pdk"
)

// config is what rz_configure received: the secret's value and the key
// handles in place of their references.
type config struct {
	Token  string `json:"token"`
	Signer int32  `json:"signer"`
	ES     int32  `json:"es"`
}

// cfg is the configured config.
var cfg config

// raw is the config as received, its key fields holding handles.
var raw string

// spins counts the deadline case's loop, a store the compiler keeps.
var spins int

func init() {
	pdk.SetConfigure(func(b []byte) error {
		raw = string(b)
		return json.Unmarshal(b, &cfg)
	})
}

// main never runs in a reactor; the host calls the exports.
func main() {}

// report logs key=value.
func report(key, value string) { _ = pdk.Log(abi.LevelInfo, key+"="+value) }

// errName names a Host Function error for a report.
func errName(err error) string {
	if e, ok := err.(*pdk.Error); ok {
		switch e.Code {
		case abi.ErrAbsent:
			return "absent"
		case abi.ErrPhase:
			return "phase"
		case abi.ErrBudget:
			return "budget"
		case abi.ErrLimit:
			return "limit"
		case abi.ErrUnavailable:
			return "unavailable"
		case abi.ErrInvalid:
			return "invalid"
		case abi.ErrDenied:
			return "denied"
		}
	}
	return "error"
}

// value reports a value or its error.
func value(b []byte, err error) string {
	if err != nil {
		return "!" + errName(err)
	}
	return string(b)
}

// testCase is the case the request names.
func testCase() string {
	v, _ := pdk.RequestHeader("x-case")
	return v
}

//go:wasmexport rz_on_request_headers
func onRequestHeaders() int32 {
	switch testCase() {
	case "info":
		for f := abi.RequestInfoFieldMethod; f <= abi.RequestInfoFieldRoute; f++ {
			v, err := pdk.RequestInfo(f)
			report("info."+strconv.Itoa(int(f)), value([]byte(v), err))
		}
	case "headers":
		v, err := pdk.RequestHeader("x-one")
		report("get", value([]byte(v), err))
		auth, err := pdk.RequestHeader("authorization")
		report("authlen", value([]byte(strconv.Itoa(len(auth))), err))
		_, err = pdk.RequestHeader("x-missing")
		report("missing", value(nil, err))
		hs, err := pdk.RequestHeaders()
		var parts []string
		for _, h := range hs {
			parts = append(parts, h.Name+":"+h.Value)
		}
		report("list", value([]byte(strings.Join(parts, ",")), err))
		report("set", value(nil, pdk.SetRequestHeader("x-set", "yes")))
		report("longvalue", value(nil, pdk.SetRequestHeader("x-set", strings.Repeat("v", 8<<10+1))))
		report("remove", value(nil, pdk.RemoveRequestHeader("x-gone")))
		report("badname", value(nil, pdk.SetRequestHeader("bad name", "v")))
	case "consumer":
		for f := abi.ConsumerInfoFieldName; f <= abi.ConsumerInfoFieldClaims; f++ {
			v, err := pdk.ConsumerInfo(f)
			report("consumer."+strconv.Itoa(int(f)), value([]byte(v), err))
		}
	case "respond":
		if err := pdk.SendResponse(451, []byte("blocked")); err != nil {
			return pdk.CannotDecide
		}
		return pdk.Respond
	case "context":
		report("set", value(nil, pdk.ContextSet("k", []byte("v1"))))
	case "context-fresh":
		v, err := pdk.ContextGet("k")
		report("ctx", value(v, err))
	case "state":
		n, err := pdk.StateIncr("hits", 2, 60000)
		report("incr", value([]byte(strconv.FormatInt(n, 10)), err))
	case "state-get":
		v, err := pdk.StateGet("hits")
		report("get", value(v, err))
	case "state-budget":
		_, _ = pdk.StateIncr("hits", 1, 60000)
		_, err := pdk.StateGet("hits")
		report("second", value(nil, err))
	case "metric":
		report("ok", value(nil, pdk.MetricAdd("hits", 1)))
		report("bad", value(nil, pdk.MetricAdd("Bad Name", 1)))
		report("negative", value(nil, pdk.MetricAdd("hits", -1)))
	case "crypto":
		d, err := pdk.Digest(abi.AlgSHA256, []byte("abc"))
		report("digest", value([]byte(hex.EncodeToString(d)), err))
		m, err := pdk.HMAC(abi.AlgSHA256, []byte("key"), []byte("abc"))
		report("hmac", value([]byte(hex.EncodeToString(m)), err))
		k, err := pdk.Key(cfg.Signer).HMAC([]byte("abc"))
		report("keyhmac", value([]byte(hex.EncodeToString(k)), err))
		es := pdk.Key(cfg.ES)
		sig, err := es.Sign([]byte("abc"))
		report("signlen", value([]byte(strconv.Itoa(len(sig))), err))
		report("verify", value([]byte("ok"), es.Verify([]byte("abc"), sig)))
		report("verifybad", value([]byte("ok"), es.Verify([]byte("abd"), sig)))
		report("unknownkey", value(pdk.Key(99).HMAC([]byte("abc"))))
		report("handles", strconv.Itoa(int(cfg.Signer))+","+strconv.Itoa(int(cfg.ES)))
		report("keyless", strconv.FormatBool(!strings.Contains(raw, "PRIVATE KEY") && !strings.Contains(raw, "hmac-secret")))
	case "clock":
		n, err := pdk.ClockNow()
		report("now", value([]byte(strconv.FormatInt(n, 10)), err))
		b := make([]byte, 4)
		report("random", value([]byte(hex.EncodeToString(b)), pdk.RandomBytes(b)))
	case "log":
		_ = pdk.Log(abi.LevelDebug, "level-debug")
		_ = pdk.Log(abi.LevelWarn, "level-warn")
		_ = pdk.Log(abi.LevelError, "level-error")
	case "secret":
		report("token", cfg.Token)
	case "advisory":
		_, err := pdk.RequestHeader("x-missing")
		report("missing", value(nil, err))
	case "trap":
		panic("conformance trap")
	case "deadline":
		for {
			spins++
		}
	case "parked":
		_, err := pdk.StateGet("parked")
		report("get", value(nil, err))
		for {
			spins++
		}
	case "memory":
		b := make([]byte, 64<<20)
		b[len(b)-1] = 1
		report("len", strconv.Itoa(len(b)))
	}
	return pdk.Continue
}

//go:wasmexport rz_on_request_body
func onRequestBody() int32 {
	if testCase() == "body" {
		b, err := pdk.RequestBody()
		report("len", value([]byte(strconv.Itoa(len(b))), err))
		report("replace", value(nil, pdk.ReplaceRequestBody([]byte(strings.ToUpper(string(b))))))
	}
	return pdk.Continue
}

//go:wasmexport rz_on_route
func onRoute() int32 { return pdk.Continue }

//go:wasmexport rz_on_upstream_request
func onUpstreamRequest() int32 {
	if testCase() == "upstream" {
		report("set", value(nil, pdk.SetRequestHeader("x-leg", "1")))
	}
	return pdk.Continue
}

//go:wasmexport rz_on_upstream_response_headers
func onUpstreamResponseHeaders() int32 {
	if testCase() == "response" {
		v, err := pdk.ResponseHeader("x-up")
		report("up", value([]byte(v), err))
		report("set", value(nil, pdk.SetResponseHeader("x-seen", "1")))
	}
	return pdk.Continue
}

//go:wasmexport rz_on_upstream_response_body
func onUpstreamResponseBody() int32 {
	if testCase() == "response" {
		b, err := pdk.ResponseBody()
		report("body", value(b, err))
		report("replace", value(nil, pdk.ReplaceResponseBody([]byte(strings.ToUpper(string(b))))))
	}
	return pdk.Continue
}

//go:wasmexport rz_on_response
func onResponse() int32 {
	switch testCase() {
	case "response":
		report("final", value(nil, pdk.SetResponseHeader("x-final", "1")))
	case "context":
		v, err := pdk.ContextGet("k")
		report("ctx", value(v, err))
	case "sticky":
		// request_header_set is not valid in onResponse: ERR_PHASE is
		// sticky, so the call fails whatever the guest returns.
		_ = pdk.SetRequestHeader("x", "y")
	}
	return pdk.Continue
}

//go:wasmexport rz_on_log
func onLog() int32 { return pdk.Continue }

//go:wasmexport rz_on_chunk
func onChunk() int32 {
	b, dir, err := pdk.ReadChunk()
	report("chunk", value(b, err))
	report("dir", strconv.Itoa(int(dir)))
	report("replace", value(nil, pdk.ReplaceChunk([]byte(strings.ToUpper(string(b))))))
	if string(b) == "end" {
		return pdk.EndStream
	}
	return pdk.Continue
}

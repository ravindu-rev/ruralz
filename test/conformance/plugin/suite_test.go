// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package plugin is the Plugin ABI conformance suite
// (docs/engineering/03-testing-and-quality-strategy.md "Conformance
// suites", docs/architecture/05-wasm-plugin-system.md "Test harness"): the
// promise to Plugin authors that a PDK passing it runs on every Node. It
// builds the conformance guests of each PDK from testdata, the Go PDK's with
// TinyGo, the Rust PDK's with cargo for each wasm32 target and the TypeScript
// PDK's and the C# PDK's as ruralz plugin build does, and runs them on the
// Plugin host a Node runs through internal/pluginhost/harness: every Host
// Function and its error results, the header list encoding, the WASI table,
// advisory and sticky errors, key handles that sign, verify and compute HMACs
// while no key byte reaches the guest, secrets that reach only rz_configure,
// per-request state that never crosses requests, a Plugin without
// credentials.read that cannot read authorization, and the scaffold guests
// activating. The Plugin limits run on a manually advanced clock, so a deadline
// fires only where a case advances it. A PDK whose toolchain is missing skips,
// unless RURALZ_TEST_PDK_TOOLCHAINS is required, as in CI
// (internal/testkit/pluginbuild).
package plugin

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/harness"
	"github.com/ravindu-rev/ruralz/internal/redact"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// allCapabilities grants every Capability of Plugin ABI v1.
func allCapabilities() []v1alpha1.Capability {
	return []v1alpha1.Capability{
		v1alpha1.CapabilityCredentialsRead, v1alpha1.CapabilityRequestBodyRead, v1alpha1.CapabilityRequestHeadersRead,
		v1alpha1.CapabilityResponseBodyRead, v1alpha1.CapabilityStreamRead, v1alpha1.CapabilityResponseSend,
		v1alpha1.CapabilityStateRead, v1alpha1.CapabilityStateWrite, v1alpha1.CapabilityRequestHeadersWrite,
		v1alpha1.CapabilityRequestBodyWrite, v1alpha1.CapabilityConsumerRead, v1alpha1.CapabilityResponseHeadersWrite,
		v1alpha1.CapabilityResponseBodyWrite, v1alpha1.CapabilityStreamWrite, v1alpha1.CapabilityLogWrite,
		v1alpha1.CapabilityMetricsWrite, v1alpha1.CapabilityClockRead, v1alpha1.CapabilityRandomRead,
		v1alpha1.CapabilityRequestMetadataRead, v1alpha1.CapabilityResponseHeadersRead, v1alpha1.CapabilityContextUse,
		v1alpha1.CapabilityCryptoUse,
	}
}

// allPhases are the Phases the full guest exports.
func allPhases() []v1alpha1.Phase {
	return []v1alpha1.Phase{
		v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody, v1alpha1.PhaseOnRoute,
		v1alpha1.PhaseOnUpstreamRequest, v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnUpstreamResponseBody,
		v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog, v1alpha1.PhaseOnChunk,
	}
}

// wasiCapabilities are the Capabilities a TinyGo runtime's WASI imports
// need, which the Go scaffold grants.
func wasiCapabilities() []v1alpha1.Capability {
	return []v1alpha1.Capability{v1alpha1.CapabilityClockRead, v1alpha1.CapabilityRandomRead, v1alpha1.CapabilityLogWrite}
}

// Secrets of the full guest's config, test values of the harness's
// secret store.
const (
	token      = "tok-secret-0123456789"
	hmacSecret = "hmac-secret-bytes-0123456789abcd" //nolint:gosec // G101: a test value, not a credential
)

// newClock returns a harness Clock at the suite's start on a manually
// advanced base, so no Plugin limit fires unless a case advances the base.
func newClock() (*harness.Clock, *clocktest.Fake) {
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	base := clocktest.New(start)
	return harness.NewClock(start, base), base
}

// fullOptions are the full guest's Plugin: every Phase and Capability, and
// a configSchema with a secret field and an HMAC and an ES256 key field,
// under the default limits.
func fullOptions(t *testing.T, bin []byte, clk *harness.Clock, st *harness.StateStore) harness.Options {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	ref := func(name string) map[string]any {
		return map[string]any{"secretRef": map[string]any{"provider": "env", "name": name}}
	}
	cfg, err := json.Marshal(map[string]any{"token": ref("TOKEN"), "signer": ref("SIGNER"), "es": ref("ES")})
	if err != nil {
		t.Fatal(err)
	}
	return harness.Options{
		Binary: bin, Config: cfg, Clock: clk, State: st,
		Spec: v1alpha1.PluginSpec{
			ABI: v1alpha1.PluginABIV1, Phases: allPhases(), Capabilities: allCapabilities(),
			ConfigSchema: map[string]any{"type": "object", "properties": map[string]any{
				"token":  map[string]any{"x-ruralz-secret": true},
				"signer": map[string]any{"x-ruralz-key": map[string]any{"algorithm": "HS256", "operations": []any{"hmac"}}},
				"es":     map[string]any{"x-ruralz-key": map[string]any{"algorithm": "ES256", "operations": []any{"sign", "verify"}}},
			}},
		},
		Secrets: map[v1alpha1.SecretRef][]byte{
			{Provider: v1alpha1.SecretProviderEnv, Name: "TOKEN"}:  []byte(token),
			{Provider: v1alpha1.SecretProviderEnv, Name: "SIGNER"}: []byte(hmacSecret),
			{Provider: v1alpha1.SecretProviderEnv, Name: "ES"}:     pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}),
		},
	}
}

// call is one request through some Phases: the Results and the guest's
// key=value reports, as its log lines wrote them.
type call struct {
	results []harness.Result
	report  map[string]string
	logs    []harness.Log
}

// run sends one request of case c through phases on p.
func run(t *testing.T, p *harness.Plugin, c string, req harness.Request, phases ...phase.Phase) call {
	t.Helper()
	out, err := runCase(t.Context(), p, c, req, phases...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// tick is one advance of the clock in runAdvancing: to a timer due by after
// the previous one.
type tick struct {
	by time.Duration
	// report, unless empty, is what the guest reports before the advance. A
	// call that resumes arms its timer before the guest goes on.
	report string
}

// reportWait bounds in real time how long a guest takes to report.
const reportWait = time.Minute

// runAdvancing runs case c through phases on p in a goroutine while, for
// each tick in order, it waits until the base has a timer due that much
// after the previous due time, the start for the first, and advances the
// base to it: the Plugin limits fire only there.
func runAdvancing(t *testing.T, p *harness.Plugin, base *clocktest.Fake, c string, ticks []tick, phases ...phase.Phase) call {
	t.Helper()
	type result struct {
		out call
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := runCase(t.Context(), p, c, harness.Request{}, phases...)
		done <- result{out, err}
	}()
	at := base.Now()
	for _, k := range ticks {
		at = at.Add(k.by)
		if err := base.BlockUntilDue(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		if k.report != "" {
			awaitReport(t, p, k.report)
		}
		base.Set(at)
	}
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	return r.out
}

// awaitReport waits until the guest reported key.
func awaitReport(t *testing.T, p *harness.Plugin, key string) {
	t.Helper()
	for deadline := time.After(reportWait); ; {
		if slices.ContainsFunc(p.Logs(), func(l harness.Log) bool { return strings.HasPrefix(l.Text, key+"=") }) {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("the guest reported no %s within %s", key, reportWait)
		case <-time.After(time.Millisecond):
		}
	}
}

// runCase sends one request of case c through phases on p.
func runCase(ctx context.Context, p *harness.Plugin, c string, req harness.Request, phases ...phase.Phase) (call, error) {
	if req.Header == nil {
		req.Header = http.Header{}
	}
	req.Header.Set("x-case", c)
	before := len(p.Logs())
	x := p.NewRequest(req)
	var out call
	for _, ph := range phases {
		r, err := x.Call(ctx, ph)
		if err != nil {
			x.Finish(ctx)
			return call{}, err
		}
		out.results = append(out.results, r)
	}
	x.Finish(ctx)
	out.logs = p.Logs()[before:]
	out.report = map[string]string{}
	for _, l := range out.logs {
		if k, v, ok := strings.Cut(l.Text, "="); ok {
			out.report[k] = v
		}
	}
	return out, nil
}

// want checks reports.
func (c call) want(t *testing.T, kv map[string]string) {
	t.Helper()
	for k, v := range kv {
		if got, ok := c.report[k]; !ok || got != v {
			t.Errorf("%s = %q (present %v), want %q; reports %v", k, got, ok, v, c.report)
		}
	}
}

// outcome checks a Result's outcome and code.
func outcome(t *testing.T, r harness.Result, want filter.Outcome, code string) {
	t.Helper()
	if r.Outcome != want || r.Code != code {
		t.Errorf("outcome %v code %q (err %v), want %v %q", r.Outcome, r.Code, r.Err, want, code)
	}
}

// TestFullGuest runs every Host Function through each PDK.
func TestFullGuest(t *testing.T) {
	eachFlavor(t, func(t *testing.T, f *flavor) {
		clk, _ := newClock()
		st := harness.NewStateStore(clk)
		p, err := harness.Load(t.Context(), fullOptions(t, f.guests["full"], clk, st))
		if err != nil {
			t.Fatalf("the full guest does not activate: %v", err)
		}
		defer p.Close()

		t.Run("request_info", func(t *testing.T) {
			c := run(t, p, "info", harness.Request{
				Method: "POST", Scheme: "https", Host: "shop.test", Path: "/a/b", RawQuery: "x=1",
				Source: netip.MustParseAddrPort("192.0.2.7:4242"), Route: "orders",
			}, phase.OnRequestHeaders)
			c.want(t, map[string]string{
				"info.0": "POST", "info.1": "https", "info.2": "shop.test", "info.3": "/a/b",
				"info.4": "x=1", "info.5": "192.0.2.7", "info.6": "orders",
			})
		})
		t.Run("request headers and the header list encoding", func(t *testing.T) {
			c := run(t, p, "headers", harness.Request{Header: http.Header{
				"X-One": {"1"}, "X-Gone": {"z"}, "Authorization": {"Bearer t"},
			}}, phase.OnRequestHeaders)
			// With credentials.read the guest reads authorization, and its
			// log lines redact the value (docs/architecture/
			// 05-wasm-plugin-system.md "Credentials").
			c.want(t, map[string]string{
				"get": "1", "authlen": "8", "missing": "!absent", "set": "", "longvalue": "!limit", "remove": "", "badname": "!invalid",
				"list": "authorization:" + redact.Marker + ",x-case:headers,x-gone:z,x-one:1",
			})
			h := c.results[0].RequestHeader
			if h.Get("x-set") != "yes" || h.Get("x-gone") != "" {
				t.Errorf("request header after the call = %v", h)
			}
		})
		t.Run("request body", func(t *testing.T) {
			c := run(t, p, "body", harness.Request{Body: []byte("hello")}, phase.OnRequestBody)
			c.want(t, map[string]string{"len": "5", "replace": ""})
			if string(c.results[0].RequestBody) != "HELLO" {
				t.Errorf("body = %q", c.results[0].RequestBody)
			}
		})
		t.Run("consumer_info", func(t *testing.T) {
			c := run(t, p, "consumer", harness.Request{Consumer: &harness.Consumer{
				Name: "acme", Tier: "gold", Tags: []string{"a", "b"}, Method: "api-key", Claims: []byte(`{"sub":"u1"}`),
			}}, phase.OnRequestHeaders)
			c.want(t, map[string]string{
				"consumer.0": "acme", "consumer.1": "gold", "consumer.2": `["a","b"]`,
				"consumer.3": "api-key", "consumer.4": `{"sub":"u1"}`,
			})
			run(t, p, "consumer", harness.Request{}, phase.OnRequestHeaders).want(t, map[string]string{
				"consumer.0": "!absent", "consumer.4": "!absent",
			})
		})
		t.Run("response_send", func(t *testing.T) {
			c := run(t, p, "respond", harness.Request{}, phase.OnRequestHeaders)
			r := c.results[0]
			outcome(t, r, filter.Respond, "")
			if r.Response == nil || r.Response.Status != 451 || string(r.Response.Body) != "blocked" {
				t.Errorf("response = %+v", r.Response)
			}
		})
		t.Run("upstream leg and response", func(t *testing.T) {
			c := run(t, p, "upstream", harness.Request{}, phase.OnUpstreamRequest)
			c.want(t, map[string]string{"set": ""})
			if c.results[0].RequestHeader.Get("x-leg") != "1" {
				t.Errorf("leg header = %v", c.results[0].RequestHeader)
			}
			c = run(t, p, "response", harness.Request{Response: harness.Response{
				Header: http.Header{"X-Up": {"u"}}, Body: []byte("abc"),
			}}, phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody, phase.OnResponse)
			c.want(t, map[string]string{"up": "u", "set": "", "body": "abc", "replace": "", "final": ""})
			last := c.results[2]
			if last.ResponseHeader.Get("x-seen") != "1" || last.ResponseHeader.Get("x-final") != "1" || string(last.ResponseBody) != "ABC" {
				t.Errorf("response after the calls: %v %q", last.ResponseHeader, last.ResponseBody)
			}
		})
		t.Run("chunks", func(t *testing.T) {
			c := run(t, p, "chunk", harness.Request{Chunk: []byte("data"), ChunkToClient: true}, phase.OnChunk)
			c.want(t, map[string]string{"chunk": "data", "dir": "1", "replace": ""})
			if r := c.results[0]; string(r.Chunk) != "DATA" || r.EndStream {
				t.Errorf("chunk result %q end %v", r.Chunk, r.EndStream)
			}
			c = run(t, p, "chunk", harness.Request{Chunk: []byte("end")}, phase.OnChunk)
			c.want(t, map[string]string{"dir": "0"})
			if !c.results[0].EndStream {
				t.Error("END_STREAM did not end the stream")
			}
		})
		t.Run("context stays within its request", func(t *testing.T) {
			run(t, p, "context", harness.Request{}, phase.OnRequestHeaders, phase.OnResponse).
				want(t, map[string]string{"set": "", "ctx": "v1"})
			run(t, p, "context-fresh", harness.Request{}, phase.OnRequestHeaders).
				want(t, map[string]string{"ctx": "!absent"})
		})
		t.Run("State Store", func(t *testing.T) {
			run(t, p, "state", harness.Request{}, phase.OnRequestHeaders).want(t, map[string]string{"incr": "2"})
			run(t, p, "state-get", harness.Request{}, phase.OnRequestHeaders).want(t, map[string]string{"get": "2"})
			st.FailNext(statestore.ErrTimeout)
			c := run(t, p, "state-get", harness.Request{}, phase.OnRequestHeaders)
			c.want(t, map[string]string{"get": "!unavailable"})
			outcome(t, c.results[0], filter.Continue, "")
			c = run(t, p, "state-budget", harness.Request{}, phase.OnRequestHeaders)
			c.want(t, map[string]string{"second": "!budget"})
			outcome(t, c.results[0], filter.CannotDecide, "RZ-PLG-006")
		})
		t.Run("metric_add", func(t *testing.T) {
			c := run(t, p, "metric", harness.Request{}, phase.OnRequestHeaders)
			c.want(t, map[string]string{"ok": "", "bad": "!invalid", "negative": "!limit"})
			outcome(t, c.results[0], filter.Continue, "")
		})
		t.Run("cryptography and key handles", func(t *testing.T) {
			digest := sha256.Sum256([]byte("abc"))
			mac := func(key string) string {
				m := hmac.New(sha256.New, []byte(key))
				m.Write([]byte("abc"))
				return hex.EncodeToString(m.Sum(nil))
			}
			run(t, p, "crypto", harness.Request{}, phase.OnRequestHeaders).want(t, map[string]string{
				"digest": hex.EncodeToString(digest[:]), "hmac": mac("key"), "keyhmac": mac(hmacSecret),
				"signlen": "64", "verify": "ok", "verifybad": "!invalid", "unknownkey": "!invalid",
				// Handles are numbered from 1 in path order: es, then signer.
				"handles": "2,1", "keyless": "true",
			})
		})
		t.Run("clock and random", func(t *testing.T) {
			c := run(t, p, "clock", harness.Request{}, phase.OnRequestHeaders)
			c.want(t, map[string]string{"now": strconv.FormatInt(clk.Now().UnixNano(), 10)})
			if !regexp.MustCompile(`^[0-9a-f]{8}$`).MatchString(c.report["random"]) {
				t.Errorf("random = %q", c.report["random"])
			}
		})
		t.Run("log levels", func(t *testing.T) {
			c := run(t, p, "log", harness.Request{}, phase.OnRequestHeaders)
			levels := map[string]string{}
			for _, l := range c.logs {
				levels[l.Text] = l.Level.String()
			}
			for text, level := range map[string]string{"level-debug": "DEBUG", "level-warn": "WARN", "level-error": "ERROR"} {
				if levels[text] != level {
					t.Errorf("%s logged at %q, want %s", text, levels[text], level)
				}
			}
		})
		t.Run("advisory and sticky errors", func(t *testing.T) {
			c := run(t, p, "advisory", harness.Request{}, phase.OnRequestHeaders)
			c.want(t, map[string]string{"missing": "!absent"})
			outcome(t, c.results[0], filter.Continue, "")
			c = run(t, p, "sticky", harness.Request{}, phase.OnResponse)
			outcome(t, c.results[0], filter.CannotDecide, "RZ-PLG-006")
		})
		t.Run("secrets reach only rz_configure", func(t *testing.T) {
			// The guest logs the token rz_configure gave it; the host
			// redacts the exact secret value in guest logs.
			c := run(t, p, "secret", harness.Request{}, phase.OnRequestHeaders)
			c.want(t, map[string]string{"token": redact.Marker})
			for _, l := range c.logs {
				if strings.Contains(l.Text, token) {
					t.Errorf("a guest log shows the secret: %q", l.Text)
				}
			}
		})
	})
}

// TestFaults: a guest that traps, outruns its call deadline or grows past
// its memory limit fails the call with RZ-PLG-001, RZ-PLG-002 or
// RZ-PLG-003, through each PDK's panic and allocation paths. Each case
// loads its own Plugin, so no fault breaker carries over.
func TestFaults(t *testing.T) {
	eachFlavor(t, func(t *testing.T, f *flavor) {
		for _, tc := range []struct {
			name, code string
			// ticks are the advances of the base the case needs.
			ticks []tick
		}{
			{name: "trap", code: pluginhost.CodeTrap},
			{name: "deadline", code: pluginhost.CodeDeadline, ticks: []tick{{by: pluginhost.DefaultTimeout}}},
			{name: "memory", code: pluginhost.CodeMemory},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clk, base := newClock()
				p, err := harness.Load(t.Context(), fullOptions(t, f.guests["full"], clk, harness.NewStateStore(clk)))
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				c := runAdvancing(t, p, base, tc.name, tc.ticks, phase.OnRequestHeaders)
				outcome(t, c.results[0], filter.CannotDecide, tc.code)
			})
		}
	})
}

// TestParkedCallStopsTheDeadline: a state_get parked longer than the
// default limits.timeout, within the State Store timeout, returns without
// RZ-PLG-002, and the guest then looping past its remaining time gets
// RZ-PLG-002 (ADR-0004 "Confirmation").
func TestParkedCallStopsTheDeadline(t *testing.T) {
	eachFlavor(t, func(t *testing.T, f *flavor) {
		const parked = 8 * pluginhost.DefaultTimeout
		clk, base := newClock()
		st := harness.NewStateStore(clk)
		p, err := harness.Load(t.Context(), fullOptions(t, f.guests["full"], clk, st))
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		st.Delay(parked)
		c := runAdvancing(t, p, base, "parked", []tick{{by: parked}, {by: pluginhost.DefaultTimeout, report: "get"}}, phase.OnRequestHeaders)
		c.want(t, map[string]string{"get": "!absent"})
		outcome(t, c.results[0], filter.CannotDecide, pluginhost.CodeDeadline)
	})
}

// TestNoCredentialsRead: a Plugin without credentials.read cannot read
// the authorization header, by name or in the list.
func TestNoCredentialsRead(t *testing.T) {
	eachFlavor(t, func(t *testing.T, f *flavor) {
		caps := []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead}
		if f.WASI {
			caps = append(caps, wasiCapabilities()...)
		}
		clk, _ := newClock()
		p, err := harness.Load(t.Context(), harness.Options{Binary: f.guests["headers"], Clock: clk, Spec: v1alpha1.PluginSpec{
			ABI: v1alpha1.PluginABIV1, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}, Capabilities: caps,
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		x := p.NewRequest(harness.Request{Header: http.Header{"Authorization": {"Bearer secret"}, "X-A": {"b"}}})
		r, err := x.Call(t.Context(), phase.OnRequestHeaders)
		if err != nil {
			t.Fatal(err)
		}
		outcome(t, r, filter.Continue, "")
	})
}

// TestScaffold: each PDK's scaffold activates and continues, the Go one
// through the WASI table: fmt's write to standard output is a guest log
// line, and time and crypto/rand read the host clock and random source.
func TestScaffold(t *testing.T) {
	eachFlavor(t, func(t *testing.T, f *flavor) {
		var caps []v1alpha1.Capability
		if f.WASI {
			caps = wasiCapabilities()
		}
		clk, _ := newClock()
		p, err := harness.Load(t.Context(), harness.Options{Binary: f.guests["scaffold"], Clock: clk, Spec: v1alpha1.PluginSpec{
			ABI: v1alpha1.PluginABIV1, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}, Capabilities: caps,
		}})
		if err != nil {
			t.Fatalf("the scaffold does not activate: %v", err)
		}
		defer p.Close()
		c := run(t, p, "scaffold", harness.Request{}, phase.OnRequestHeaders)
		outcome(t, c.results[0], filter.Continue, "")
		if f.WASI {
			found := false
			for _, l := range c.logs {
				found = found || strings.HasPrefix(l.Text, "scaffold ")
			}
			if !found {
				t.Errorf("no fd_write line among %+v", c.logs)
			}
		}
	})
}

// TestCapabilityExcess: a guest whose imports need a Capability its spec
// does not grant fails activation with RZ-CFG-050.
func TestCapabilityExcess(t *testing.T) {
	eachFlavor(t, func(t *testing.T, f *flavor) {
		clk, _ := newClock()
		_, err := harness.Load(t.Context(), harness.Options{Binary: f.guests["full"], Clock: clk, Spec: v1alpha1.PluginSpec{
			ABI: v1alpha1.PluginABIV1, Phases: allPhases(), Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityLogWrite},
		}})
		if code, _ := errcode.CodeOf(err); code != "RZ-CFG-050" {
			t.Errorf("Load = %v, want RZ-CFG-050", err)
		}
	})
}

// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package plugin

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/harness"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The guests of testdata/csharp beside those that every PDK has, by the names of
// their modules.
const (
	// functionsGuest calls one Host Function in a call, in any Phase.
	functionsGuest = "functions"
	// runtimeGuest uses what .NET's library takes of WASI and fails in every
	// way. Its Plugin holds log.write, but neither clock.read nor random.read.
	runtimeGuest = "runtime"
	// grantedGuest is the same source with the other half of them.
	grantedGuest = "granted"
	// segmentGuest has heap segments of twice the size.
	segmentGuest = "segment"
)

// csharpGuests are the C# guests with the Capabilities of their Plugins.
func csharpGuests() []pluginbuild.CSharpGuest {
	every := slices.DeleteFunc(allCapabilities(), func(c v1alpha1.Capability) bool { return c == v1alpha1.CapabilityCredentialsRead })
	answers := []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead, v1alpha1.CapabilityResponseSend}
	return []pluginbuild.CSharpGuest{
		{Name: "full", Capabilities: allCapabilities()},
		{Name: "headers", Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead}},
		{Name: "scaffold"},
		{Name: functionsGuest, Capabilities: every},
		{Name: runtimeGuest, Capabilities: append([]v1alpha1.Capability{v1alpha1.CapabilityLogWrite}, answers...)},
		{Name: grantedGuest, Dir: runtimeGuest, Capabilities: append([]v1alpha1.Capability{v1alpha1.CapabilityClockRead, v1alpha1.CapabilityRandomRead}, answers...)},
		{Name: segmentGuest},
	}
}

// csharpGuest returns the module of a C# guest and the Capabilities its Plugin
// declares.
func csharpGuest(t *testing.T, name string) ([]byte, []v1alpha1.Capability) {
	t.Helper()
	f := flavors[slices.IndexFunc(flavors, func(f *flavor) bool { return f.Name == "csharp" })]
	pluginbuild.Check(t, f.err)
	guests := csharpGuests()
	return f.guests[name], guests[slices.IndexFunc(guests, func(g pluginbuild.CSharpGuest) bool { return g.Name == name })].Capabilities
}

// TestCSharpReproducible: a project built again, in another directory, gives the
// same module.
func TestCSharpReproducible(t *testing.T) {
	first, capabilities := csharpGuest(t, "full")
	// The work directory of this build is another than that of TestMain's.
	again, err := pluginbuild.CSharp(t.Context(), root(), filepath.Join("testdata", "csharp"), t.TempDir(),
		pluginbuild.CSharpGuest{Name: "full", Capabilities: capabilities})
	pluginbuild.Check(t, err)
	if !bytes.Equal(again["full"], first) {
		t.Errorf("two builds differ: %d and %d bytes", len(first), len(again["full"]))
	}
}

// TestCSharpCapabilities: a module asks the host for the Capabilities of the Host
// Functions that its source calls, and for those alone: neither the functions of
// the PDK that it does not call nor the .NET runtime, which imports 32 functions
// of WASI, add one.
func TestCSharpCapabilities(t *testing.T) {
	for _, g := range csharpGuests() {
		t.Run(g.Name, func(t *testing.T) {
			bin, want := csharpGuest(t, g.Name)
			// credentials.read has no Host Function of its own.
			want = slices.DeleteFunc(slices.Clone(want), func(c v1alpha1.Capability) bool { return c == v1alpha1.CapabilityCredentialsRead })
			info, err := pluginhost.Inspect(bin)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(want)
			got := slices.Sorted(slices.Values(info.Capabilities))
			if !slices.Equal(got, want) {
				t.Errorf("the module asks for %v, want %v", got, want)
			}
		})
	}
}

// hostFunction is a Host Function of Plugin ABI v1 with the Phases it is valid in
// (docs/architecture/05-wasm-plugin-system.md "Host Function table"), what the
// functions guest's call of it returns there, and what the call does, which is
// nothing that a Result shows for the functions that only return a value.
type hostFunction struct {
	name   string
	phases []phase.Phase
	value  string
	did    func(r harness.Result) bool
}

// hostFunctions returns the Host Functions, each with what its call returns for
// the request of TestCSharpHostFunctions at the time now.
func hostFunctions(now time.Time) []hostFunction {
	var every []phase.Phase
	for ph := phase.OnRequestHeaders; ph < phase.Count; ph++ {
		every = append(every, ph)
	}
	but := func(out ...phase.Phase) []phase.Phase {
		return slices.DeleteFunc(slices.Clone(every), func(ph phase.Phase) bool { return slices.Contains(out, ph) })
	}
	toUpstream := []phase.Phase{phase.OnRequestHeaders, phase.OnRequestBody, phase.OnUpstreamRequest}
	digest := sha512.Sum512([]byte("abc"))
	mac := func(h func() hash.Hash, key string) string {
		m := hmac.New(h, []byte(key))
		m.Write([]byte("abc"))
		return hex.EncodeToString(m.Sum(nil))
	}
	return []hostFunction{
		{name: "log", phases: every},
		{name: "clock_now", phases: every, value: strconv.FormatInt(now.UnixNano(), 10)},
		{name: "random_bytes", phases: every},
		{name: "request_info", phases: every, value: "PATCH"},
		{name: "request_header_get", phases: every, value: "1"},
		{name: "request_headers_list", phases: every, value: "x-case,x-one"},
		{name: "request_header_set", phases: toUpstream, did: func(r harness.Result) bool { return r.RequestHeader.Get("x-set") == "yes" }},
		{name: "request_header_remove", phases: toUpstream, did: func(r harness.Result) bool { return r.RequestHeader.Get("x-one") == "" }},
		{name: "request_body_read", phases: []phase.Phase{phase.OnRequestBody}, value: "ell"},
		{name: "request_body_replace", phases: []phase.Phase{phase.OnRequestBody}, did: func(r harness.Result) bool { return string(r.RequestBody) == "replaced" }},
		{name: "consumer_info", phases: every, value: "acme"},
		{name: "response_header_get", phases: every[phase.OnUpstreamResponseHeaders:], value: "u"},
		{
			name: "response_header_set", phases: every[phase.OnUpstreamResponseHeaders : phase.OnResponse+1],
			did: func(r harness.Result) bool { return r.ResponseHeader.Get("x-set") == "yes" },
		},
		{name: "response_body_read", phases: []phase.Phase{phase.OnUpstreamResponseBody}, value: "nswer"},
		{
			name: "response_body_replace", phases: []phase.Phase{phase.OnUpstreamResponseBody},
			did: func(r harness.Result) bool { return string(r.ResponseBody) == "replaced" },
		},
		{
			name: "response_send", phases: every[:phase.OnUpstreamRequest+1],
			did: func(r harness.Result) bool {
				return r.Response != nil && r.Response.Status == 451 && string(r.Response.Body) == "blocked"
			},
		},
		{name: "chunk_read", phases: []phase.Phase{phase.OnChunk}, value: "data"},
		{name: "chunk_replace", phases: []phase.Phase{phase.OnChunk}, did: func(r harness.Result) bool { return string(r.Chunk) == "replaced" }},
		{name: "context_get", phases: every, value: "null"},
		{name: "context_set", phases: but(phase.OnLog)},
		{name: "state_get", phases: but(phase.OnLog, phase.OnChunk), value: "4"},
		{name: "state_incr", phases: but(phase.OnChunk), value: "7"},
		{name: "metric_add", phases: every},
		{name: "crypto_digest", phases: every, value: hex.EncodeToString(digest[:])},
		{name: "crypto_hmac", phases: every, value: mac(sha512.New384, "key")},
		{name: "crypto_key_sign", phases: every, value: "64"},
		{name: "crypto_key_verify", phases: every, value: "False"},
		{name: "crypto_key_hmac", phases: every, value: mac(sha256.New, hmacSecret)},
	}
}

// functionsPlugin returns the options of the functions guest's Plugin, which makes
// calls while it configures.
func functionsPlugin(t *testing.T, clk *harness.Clock, calls ...string) harness.Options {
	t.Helper()
	bin, capabilities := csharpGuest(t, functionsGuest)
	o := fullOptions(t, bin, clk, harness.NewStateStore(clk))
	o.Spec.Capabilities = capabilities
	config := map[string]any{"calls": append([]string{}, calls...)}
	err := json.Unmarshal(o.Config, &config)
	if err == nil {
		o.Config, err = json.Marshal(config)
	}
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// TestCSharpHostFunctions: every Host Function in every Phase through its typed
// call. Where it is valid it returns its value or does its work; anywhere else the
// PDK ends the call with CANNOT_DECIDE and the guest log names the Phase, the
// Host Function and the error, which the source does not catch.
func TestCSharpHostFunctions(t *testing.T) {
	clk, _ := newClock()
	p, err := harness.Load(t.Context(), functionsPlugin(t, clk))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, f := range hostFunctions(clk.Now()) {
		t.Run(f.name, func(t *testing.T) {
			for ph := phase.OnRequestHeaders; ph < phase.Count; ph++ {
				p.SetState("count", 4)
				c := run(t, p, f.name, harness.Request{
					Method: http.MethodPatch, Header: http.Header{"X-One": {"1"}}, Body: []byte("hello"), Consumer: &harness.Consumer{Name: "acme"},
					Response: harness.Response{Header: http.Header{"X-Up": {"u"}}, Body: []byte("answer")}, Chunk: []byte("data"),
				}, ph)
				r := c.results[0]
				got, returned := c.report[f.name]
				if !slices.Contains(f.phases, ph) {
					if r.Outcome != filter.CannotDecide || r.Code != pluginhost.CodeMisuse || returned || !logged(c.logs, ph.String()+": "+f.name+": not valid in this Phase") {
						t.Errorf("in %s: outcome %v, code %q, value %q, logs %+v, want no more than ERR_PHASE", ph, r.Outcome, r.Code, got, c.logs)
					}
					continue
				}
				outcome, value := filter.Continue, f.value
				switch {
				case f.name == "response_send":
					// The guest returns RESPOND before it reports anything.
					outcome, returned = filter.Respond, !returned
				case f.name == "random_bytes" && regexp.MustCompile("^[0-9a-f]{8}$").MatchString(got):
					value = got
				case f.name == "state_incr" && ph == phase.OnLog:
					// The write waits for no answer.
					value = "0"
				}
				if r.Outcome != outcome || r.Code != "" || !returned || got != value {
					t.Errorf("in %s: outcome %v, code %q (%v), value %q (returned %v), want %v and %q", ph, r.Outcome, r.Code, r.Err, got, returned, outcome, value)
				}
				if f.did != nil && !f.did(r) {
					t.Errorf("in %s: the call changed nothing: %+v", ph, r)
				}
				if f.name == "log" && (!logged(c.logs, "a line of text") || !logged(c.logs, "a line of bytes")) {
					t.Errorf("in %s: the guest log has no line of the call: %+v", ph, c.logs)
				}
			}
		})
	}
}

// TestCSharpConfigureFunctions: Configure may log, read the clock and random bytes
// and use keys; any other Host Function refuses the config, with a line that names
// it, also where the source would go on.
func TestCSharpConfigureFunctions(t *testing.T) {
	clk, _ := newClock()
	p, err := harness.Load(t.Context(), functionsPlugin(t, clk, "log", "clock_now", "random_bytes", "crypto_digest", "crypto_hmac", "crypto_key_sign", "crypto_key_verify", "crypto_key_hmac"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if want := "clock_now=" + strconv.FormatInt(clk.Now().UnixNano(), 10); !logged(p.Logs(), want) || !logged(p.Logs(), "crypto_key_sign=64") {
		t.Errorf("the guest logged %+v as it configured", p.Logs())
	}
	for _, call := range []string{"request_info", "state_get", "context_set"} {
		_, err := harness.Load(t.Context(), functionsPlugin(t, clk, call))
		if code, _ := errcode.CodeOf(err); code != "RZ-CFG-051" {
			t.Errorf("%s: Load = %v, want RZ-CFG-051", call, err)
		}
		if failed, ok := errors.AsType[*harness.ActivationError](err); !ok || !logged(failed.Logs, "configure: "+call+": not valid in this Phase") {
			t.Errorf("%s: Load = %+v, want the guest's line of it", call, err)
		}
	}
}

// TestCSharpDenied: an operation that the declaration of a key lacks is ERR_DENIED,
// which is sticky: the call cannot decide, whether or not the source catches the
// exception.
func TestCSharpDenied(t *testing.T) {
	clk, _ := newClock()
	p, err := harness.Load(t.Context(), functionsPlugin(t, clk))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, name := range []string{"denied", "denied and caught"} {
		t.Run(name, func(t *testing.T) {
			c := run(t, p, name, harness.Request{}, phase.OnRequestHeaders)
			outcome(t, c.results[0], filter.CannotDecide, pluginhost.CodeMisuse)
			if !logged(c.logs, "onRequestHeaders: crypto_key_sign: Capability not granted") {
				t.Errorf("no log line names the Host Function: %+v", c.logs)
			}
			if name == "denied and caught" {
				c.want(t, map[string]string{name: "crypto_key_sign Denied True"})
			}
		})
	}
}

// TestCSharpText: bodies, chunks and header values pass between the host and a
// Plugin byte for byte, and as text by their UTF-8.
func TestCSharpText(t *testing.T) {
	clk, _ := newClock()
	p, err := harness.Load(t.Context(), functionsPlugin(t, clk))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	every := make([]byte, 256)
	for i := range every {
		every[i] = byte(i)
	}
	large := bytes.Repeat(every, 1<<12)
	inverted := bytes.Clone(large)
	for i := range inverted {
		inverted[i] ^= 0xff
	}
	reversed := bytes.Clone(large)
	slices.Reverse(reversed)
	for _, tc := range []struct {
		name, c    string
		body, want []byte
		value      string
	}{
		{name: "1 MiB of every byte", c: "reversed", body: large, want: reversed},
		{name: "text beyond ASCII", c: "upper case", body: []byte("naïve 🦀\x00"), want: []byte("NAÏVE 🦀\x00"), value: "8"},
		{name: "text that is not UTF-8", c: "upper case", body: []byte("a\xffb"), want: []byte("A\ufffdB"), value: "3"},
		{name: "an empty body", c: "upper case", body: []byte{}, want: []byte{}, value: "0"},
		{name: "text that has no UTF-8", c: "lone surrogate", want: []byte("a\ufffdb")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := run(t, p, tc.c, harness.Request{Body: tc.body}, phase.OnRequestBody)
			outcome(t, c.results[0], filter.Continue, "")
			if got := c.results[0].RequestBody; !bytes.Equal(got, tc.want) {
				t.Errorf("the body is %d bytes, %.60q, want %d, %.60q", len(got), got, len(tc.want), tc.want)
			}
			c.want(t, map[string]string{tc.c: tc.value})
		})
	}
	t.Run("header values", func(t *testing.T) {
		c := run(t, p, "header values", harness.Request{Header: http.Header{"X-Text": {"œuvre"}, "X-Latin": {"caf\xe9"}}}, phase.OnRequestHeaders)
		c.want(t, map[string]string{"header values": "œuvre caf\ufffd"})
		if h := c.results[0].RequestHeader; h.Get("x-copy") != "caf\xe9" || h.Get("x-euro") != "€" {
			t.Errorf("request header = %q", h)
		}
	})
	t.Run("response body", func(t *testing.T) {
		c := run(t, p, "inverted", harness.Request{Response: harness.Response{Body: large}}, phase.OnUpstreamResponseBody)
		outcome(t, c.results[0], filter.Continue, "")
		if got := c.results[0].ResponseBody; !bytes.Equal(got, inverted) {
			t.Errorf("the body is %d bytes, %.60q", len(got), got)
		}
	})
	t.Run("chunk", func(t *testing.T) {
		c := run(t, p, "extended", harness.Request{Chunk: every, ChunkToClient: true}, phase.OnChunk)
		outcome(t, c.results[0], filter.Continue, "")
		c.want(t, map[string]string{"extended": "UpstreamToClient"})
		if got := c.results[0].Chunk; !bytes.Equal(got, append(bytes.Clone(every), 0, 255)) {
			t.Errorf("the chunk is %q", got)
		}
	})
}

// runtimePlugin activates a guest of runtime/Plugin.cs on clk with a random source
// of its own. It does the case at as it configures, unless that is empty.
func runtimePlugin(t *testing.T, name, at string, clk *harness.Clock, random byte) (*harness.Plugin, error) {
	t.Helper()
	bin, capabilities := csharpGuest(t, name)
	config := map[string]string{}
	if at != "" {
		config["case"] = at
	}
	text, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	return harness.Load(t.Context(), harness.Options{
		Binary: bin, Clock: clk, Config: text, Random: harness.NewRandom(random),
		Spec: v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIV1, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}, Capabilities: capabilities},
	})
}

// startRuntime is runtimePlugin for a guest that configures, on a clock that
// stands still.
func startRuntime(t *testing.T, name string, random byte) *harness.Plugin {
	t.Helper()
	clk, _ := newClock()
	p, err := runtimePlugin(t, name, "", clk, random)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// guestLines returns the lines of the guest among logs, each after its level.
func guestLines(logs []harness.Log) []string {
	var lines []string
	for _, l := range logs {
		if l.Text != "" {
			lines = append(lines, l.Level.String()+" "+l.Text)
		}
	}
	return lines
}

// TestCSharpSandbox: .NET's own library finds an empty sandbox. The clock, random
// bytes and the log are those of the host where the Plugin holds their Capability.
// Without it the wall clock and random bytes end the call, other clocks count
// their readings and what the library prints goes nowhere.
func TestCSharpSandbox(t *testing.T) {
	const (
		noClock  = "ERROR the wall clock needs the Capability clock.read"
		noRandom = "ERROR random bytes need the Capability random.read"
	)
	// A guest serves its cases one after another. One that fails costs the instance
	// it ran in, and the next case finds a fresh one.
	plugins := map[string]*harness.Plugin{runtimeGuest: startRuntime(t, runtimeGuest, 0), grantedGuest: startRuntime(t, grantedGuest, 0)}
	for _, tc := range []struct {
		guest, c string
		// answer matches what the guest finds, and code is why it does not end.
		answer, code string
		log          []string
	}{
		{guest: runtimeGuest, c: "environment", answer: "0 variables, 0 arguments"},
		{guest: runtimeGuest, c: "file", answer: "DirectoryNotFoundException"},
		{guest: runtimeGuest, c: "console", answer: "no input", log: []string{"INFO printed", "ERROR printed as an error"}},
		{guest: runtimeGuest, c: "wall clock", code: pluginhost.CodeTrap, log: []string{noClock}},
		{guest: runtimeGuest, c: "stopwatch", answer: "1"},
		{guest: runtimeGuest, c: "sleep", answer: "slept"},
		{guest: runtimeGuest, c: "random", code: pluginhost.CodeTrap, log: []string{noRandom}},
		{guest: runtimeGuest, c: "guid", code: pluginhost.CodeTrap, log: []string{noRandom}},
		{guest: runtimeGuest, c: "cryptographic random", code: pluginhost.CodeTrap, log: []string{"ERROR onRequestHeaders: System.PlatformNotSupportedException: System.Security.Cryptography is not supported on this platform."}},
		{guest: runtimeGuest, c: "catches", answer: "caught"},
		{guest: runtimeGuest, c: "makes garbage", answer: "many collections"},
		{guest: grantedGuest, c: "environment", answer: "0 variables, 0 arguments"},
		{guest: grantedGuest, c: "console", answer: "no input"},
		{guest: grantedGuest, c: "wall clock", answer: "2026-06-01T12:00:00.0000000Z"},
		{guest: grantedGuest, c: "stopwatch", answer: "0"},
		// The time passes while the guest reads it, each reading a call of the host.
		{guest: grantedGuest, c: "sleep", code: pluginhost.CodeMisuse},
		{guest: grantedGuest, c: "random", answer: "[0-9]+"},
		{guest: grantedGuest, c: "guid", answer: "[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}"},
		{guest: grantedGuest, c: "cryptographic random", code: pluginhost.CodeTrap},
		// The collector that runs hundreds of times makes no call of the host.
		{guest: grantedGuest, c: "makes garbage", answer: "many collections"},
	} {
		t.Run(tc.guest+"/"+tc.c, func(t *testing.T) {
			c := run(t, plugins[tc.guest], tc.c, harness.Request{}, phase.OnRequestHeaders)
			if lines := guestLines(c.logs); !slices.Equal(lines, tc.log) {
				t.Errorf("the guest logged %q, want %q", lines, tc.log)
			}
			if tc.code != "" {
				outcome(t, c.results[0], filter.CannotDecide, tc.code)
				return
			}
			outcome(t, c.results[0], filter.Respond, "")
			if got := answerOf(c.results[0]); !regexp.MustCompile("^(" + tc.answer + ")$").MatchString(got) {
				t.Errorf("the guest answered %q, want %q", got, tc.answer)
			}
		})
	}
}

// answerOf returns the body of the response of r, "" without one.
func answerOf(r harness.Result) string {
	if r.Response == nil {
		return ""
	}
	return string(r.Response.Body)
}

// TestCSharpSeeds: hash codes and the numbers of Random.Shared, which .NET seeds
// by itself, are alike in every instance of a Plugin without random.read, and
// follow the random source of the host in one with it.
func TestCSharpSeeds(t *testing.T) {
	for guest, same := range map[string]bool{runtimeGuest: true, grantedGuest: false} {
		first := answerOf(run(t, startRuntime(t, guest, 1), "seeds", harness.Request{}, phase.OnRequestHeaders).results[0])
		second := answerOf(run(t, startRuntime(t, guest, 2), "seeds", harness.Request{}, phase.OnRequestHeaders).results[0])
		if first == "" || (first == second) != same {
			t.Errorf("%s: two instances have the seeds %q and %q, want the same: %v", guest, first, second, same)
		}
	}
}

// csharpFaults are the cases of the runtime guest that fail, with the line of the
// guest log that tells why, which names the method when it starts with a colon:
// none for a deadline, which ends the instance between two instructions, and none
// for a recursion without end, which the runtime of the host stops.
func csharpFaults() []struct{ name, code, log string } {
	return []struct{ name, code, log string }{
		{"throws", pluginhost.CodeTrap, ": System.InvalidOperationException: boom"},
		{"initializer throws", pluginhost.CodeTrap, ": System.InvalidOperationException: no value"},
		{"loops", pluginhost.CodeDeadline, ""},
		{"recurses", pluginhost.CodeTrap, ""},
		// This one ends, after it wrote past the stack of its references: the guest
		// gets to no Host Function and to no answer, with what it then holds.
		{"recurses and returns", pluginhost.CodeTrap, "stack overflow"},
		{"allocates", pluginhost.CodeMemory, "out of memory"},
	}
}

// TestCSharpFaults: a Plugin that throws, loops, recurses too deep or allocates
// without end in a Phase fails that call alone: the next one finds a fresh
// instance. The guest log tells why when the Plugin holds log.write.
func TestCSharpFaults(t *testing.T) {
	for _, guest := range []string{runtimeGuest, grantedGuest} {
		clk, base := newClock()
		p, err := runtimePlugin(t, guest, "", clk, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		for _, f := range csharpFaults() {
			t.Run(guest+"/"+f.name, func(t *testing.T) {
				var ticks []tick
				if f.code == pluginhost.CodeDeadline {
					ticks = []tick{{by: pluginhost.DefaultTimeout}}
				}
				c := runAdvancing(t, p, base, f.name, ticks, phase.OnRequestHeaders)
				outcome(t, c.results[0], filter.CannotDecide, f.code)
				var want []string
				switch {
				case guest == grantedGuest || f.log == "":
				case strings.HasPrefix(f.log, ":"):
					want = []string{"ERROR onRequestHeaders" + f.log}
				default:
					want = []string{"ERROR " + f.log}
				}
				if got := guestLines(c.logs); !slices.Equal(got, want) {
					t.Errorf("the guest logged %q, want %q", got, want)
				}
				// The next case starts with this instance.
				outcome(t, run(t, p, "environment", harness.Request{}, phase.OnRequestHeaders).results[0], filter.Respond, "")
			})
		}
	}
}

// TestCSharpLoadFaults: a Plugin that does so as it configures, or whose Configure
// returns false, fails the activation, with what it logged.
func TestCSharpLoadFaults(t *testing.T) {
	csharpGuest(t, runtimeGuest) // Without the toolchain this ends the test, and not the goroutine below.
	for _, f := range append(csharpFaults(), struct{ name, code, log string }{name: "refuses"}) {
		t.Run(f.name, func(t *testing.T) {
			clk, base := newClock()
			done := make(chan error, 1)
			go func() {
				p, err := runtimePlugin(t, runtimeGuest, f.name, clk, 0)
				if err == nil {
					p.Close()
				}
				done <- err
			}()
			if f.code == pluginhost.CodeDeadline {
				// The limit of an activation's start.
				at := base.Now().Add(100 * time.Millisecond)
				if err := base.BlockUntilDue(t.Context(), at); err != nil {
					t.Fatal(err)
				}
				base.Set(at)
			}
			err := <-done
			if code, _ := errcode.CodeOf(err); code != "RZ-CFG-051" {
				t.Errorf("Load = %v, want RZ-CFG-051", err)
			}
			failed, ok := errors.AsType[*harness.ActivationError](err)
			if !ok {
				t.Fatalf("Load = %T", err)
			}
			if lines := guestLines(failed.Logs); f.log == "" && len(lines) != 0 || f.log != "" && !logged(failed.Logs, f.log) {
				t.Errorf("the guest logged %q, want %q", lines, f.log)
			}
		})
	}
}

// TestCSharpMemory: an instance serves 1,000 calls that together make 200 MB of
// garbage within the default limits.memoryBytes, as its collector frees what no
// call holds.
func TestCSharpMemory(t *testing.T) {
	p := startRuntime(t, runtimeGuest, 0)
	// The pool may have a few instances, each of which counts its own calls.
	const served, most = 1000, 20 * 1000
	for i := 1; ; i++ {
		r := run(t, p, "counts", harness.Request{}, phase.OnRequestHeaders).results[0]
		if r.Outcome != filter.Respond || i == most {
			t.Fatalf("call %d: outcome %v (%s, %v), the instance's call %s", i, r.Outcome, r.Code, r.Err, answerOf(r))
		}
		if answerOf(r) == strconv.Itoa(served) {
			return
		}
	}
}

// TestCSharpInitializers: classes that different calls of an instance initialize,
// each under a lock and with a field of the thread, hold what they held in every
// later call.
func TestCSharpInitializers(t *testing.T) {
	p := startRuntime(t, runtimeGuest, 0)
	// The pool may have a few instances, each of which initializes its own classes.
	const classes, entries, most = 8, 100, 20 * 8
	for i := 1; ; i++ {
		r := run(t, p, "initializes", harness.Request{}, phase.OnRequestHeaders).results[0]
		var of, held int
		if _, err := fmt.Sscanf(answerOf(r), "%d classes, %d entries", &of, &held); err != nil || r.Outcome != filter.Respond || held != of*entries || i == most {
			t.Fatalf("call %d: outcome %v (%s, %v), %q", i, r.Outcome, r.Code, r.Err, answerOf(r))
		}
		if of == classes {
			return
		}
	}
}

// TestCSharpHeapSegment: a project that raises RuralzHeapSegmentSize gives its
// Plugin a heap of larger segments, which does not start within the default
// limits.memoryBytes and does within twice as much.
func TestCSharpHeapSegment(t *testing.T) {
	bin, _ := csharpGuest(t, segmentGuest)
	for _, tc := range []struct {
		limit v1alpha1.ByteSize
		code  string
	}{{16 << 20, "RZ-CFG-051"}, {32 << 20, ""}} {
		clk, _ := newClock()
		p, err := harness.Load(t.Context(), harness.Options{Binary: bin, Clock: clk, Spec: v1alpha1.PluginSpec{
			ABI: v1alpha1.PluginABIV1, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}, Limits: &v1alpha1.PluginLimits{MemoryBytes: &tc.limit},
		}})
		if code, _ := errcode.CodeOf(err); code != tc.code {
			t.Errorf("within %d bytes: Load = %v, want %q", tc.limit, err, tc.code)
		}
		if err == nil {
			outcome(t, run(t, p, "", harness.Request{}, phase.OnRequestHeaders).results[0], filter.Continue, "")
			p.Close()
		}
	}
}

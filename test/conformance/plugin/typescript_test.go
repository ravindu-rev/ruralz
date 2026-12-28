// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package plugin

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

// script is a TypeScript Plugin of one source file.
type script struct {
	name, source string
	capabilities []v1alpha1.Capability
	phases       []v1alpha1.Phase
}

// buildScripts builds scripts as ruralz plugin build does and returns their
// modules by name.
func buildScripts(t *testing.T, scripts ...script) map[string][]byte {
	t.Helper()
	dir := t.TempDir()
	config, err := os.ReadFile(filepath.Join("testdata", "typescript", "tsconfig.json"))
	if err != nil {
		t.Fatal(err)
	}
	guests := make([]pluginbuild.TypeScriptGuest, len(scripts))
	for i, s := range scripts {
		guests[i] = pluginbuild.TypeScriptGuest{Name: s.name, Capabilities: s.capabilities}
		src := filepath.Join(dir, s.name, "src")
		if err := os.MkdirAll(src, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "plugin.ts"), []byte(s.source), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, s.name, "tsconfig.json"), config, 0o600); err != nil { //nolint:gosec // G703: a file of the test's own directory.
			t.Fatal(err)
		}
	}
	modules, err := pluginbuild.TypeScript(t.Context(), typeScriptPDK(), dir, t.TempDir(), guests...)
	pluginbuild.Check(t, err)
	return modules
}

// load activates the module bin of s on clk.
func (s script) load(t *testing.T, bin []byte, clk *harness.Clock) (*harness.Plugin, error) {
	t.Helper()
	return harness.Load(t.Context(), harness.Options{Binary: bin, Clock: clk, Spec: v1alpha1.PluginSpec{
		ABI: v1alpha1.PluginABIV1, Phases: s.phases, Capabilities: s.capabilities,
	}})
}

// start activates the module bin of s, whose limits never fire.
func (s script) start(t *testing.T, bin []byte) *harness.Plugin {
	t.Helper()
	clk, _ := newClock()
	p, err := s.load(t, bin, clk)
	if err != nil {
		t.Fatalf("the script %s does not activate: %v", s.name, err)
	}
	t.Cleanup(p.Close)
	return p
}

// logged reports whether a guest line of logs holds each of texts.
func logged(logs []harness.Log, texts ...string) bool {
	return slices.ContainsFunc(logs, func(l harness.Log) bool {
		return !slices.ContainsFunc(texts, func(text string) bool { return !strings.Contains(l.Text, text) })
	})
}

// TestTypeScriptReproducible: a project built again, in another directory,
// gives the same module.
func TestTypeScriptReproducible(t *testing.T) {
	var first map[string][]byte
	for range 2 {
		// Each work directory has a path of its own.
		f := buildTypeScript(t.Context(), t.TempDir())
		pluginbuild.Check(t, f.err)
		if first == nil {
			first = f.guests
			continue
		}
		for _, name := range guestNames() {
			if !bytes.Equal(f.guests[name], first[name]) {
				t.Errorf("two builds of %s differ", name)
			}
		}
	}
}

// TestTypeScriptUndeclared: a Host Function whose Capability the Plugin does
// not declare fails in the guest with ERR_DENIED, which is sticky: the call
// cannot decide whether or not the script catches the error. The module asks
// the host for the declared Capabilities alone, so it activates.
func TestTypeScriptUndeclared(t *testing.T) {
	s := script{
		name: "undeclared",
		source: `
import { CONTINUE, Err, HostError, Level, log, requestHeader, setRequestHeader, sticky } from "@ruralz/pdk";
import type { PhaseResult } from "@ruralz/pdk";

export function onRequestHeaders(): PhaseResult {
  if (requestHeader("x-case") === "uncaught") {
    setRequestHeader("x-a", "1");
  }
  try {
    setRequestHeader("x-a", "1");
  } catch (error) {
    const denied = error instanceof HostError && error.code === Err.Denied && sticky(error);
    log(Level.Info, "denied=" + String(denied));
  }
  return CONTINUE;
}
`,
		capabilities: []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead, v1alpha1.CapabilityLogWrite},
		phases:       []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
	}
	bin := buildScripts(t, s)[s.name]
	info, err := pluginhost.Inspect(bin)
	if err != nil || !slices.Equal(info.Capabilities, s.capabilities) {
		t.Errorf("the module requests %v (%v), want %v", info.Capabilities, err, s.capabilities)
	}
	p := s.start(t, bin)
	for _, c := range []string{"uncaught", "caught"} {
		t.Run(c, func(t *testing.T) {
			got := run(t, p, c, harness.Request{}, phase.OnRequestHeaders)
			outcome(t, got.results[0], filter.CannotDecide, "RZ-PLG-011")
			if got.results[0].RequestHeader.Get("x-a") != "" {
				t.Error("the call changed the request")
			}
			if (got.report["denied"] == "true") != (c == "caught") {
				t.Errorf("reports %v", got.report)
			}
			if !logged(got.logs, "request_header_set") {
				t.Errorf("no log line names the Host Function: %+v", got.logs)
			}
		})
	}
}

// faults are the ways a script fails to end, each a statement, with what the
// guest log says of it: nothing for a deadline, which ends the instance
// between two instructions.
func faults() []struct{ name, statement, code, log string } {
	return []struct{ name, statement, code, log string }{
		{"throws", `throw new Error("boom");`, pluginhost.CodeTrap, "Error: boom"},
		{"loops", `for (;;);`, pluginhost.CodeDeadline, ""},
		{"loops in a regular expression", `/^(a+)+$/.test("a".repeat(64) + "b");`, pluginhost.CodeDeadline, ""},
		{"recurses", `(function again(n: number): number { return again(n + 1) + 1; })(0);`, pluginhost.CodeTrap, "RangeError"},
		{"allocates", `const kept: string[] = []; for (;;) kept.push(String(kept.length).padStart(1 << 16));`, pluginhost.CodeMemory, "out of memory"},
	}
}

// TestTypeScriptFaults: a script that throws, loops, recurses or allocates
// without end in a Phase fails that call alone: the next one finds a fresh
// instance.
func TestTypeScriptFaults(t *testing.T) {
	source := `
import { CONTINUE, requestHeader } from "@ruralz/pdk";
import type { PhaseResult } from "@ruralz/pdk";

export function onRequestHeaders(): PhaseResult {
  switch (requestHeader("x-case")) {
`
	for _, f := range faults() {
		source += "    case \"" + f.name + "\": {\n      " + f.statement + "\n      break;\n    }\n"
	}
	source += "  }\n  return CONTINUE;\n}\n"
	s := script{
		name: "faults", source: source, phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
		capabilities: []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead, v1alpha1.CapabilityLogWrite},
	}
	bin := buildScripts(t, s)[s.name]
	for _, f := range faults() {
		t.Run(f.name, func(t *testing.T) {
			clk, base := newClock()
			p, err := s.load(t, bin, clk)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			var ticks []tick
			if f.code == pluginhost.CodeDeadline {
				ticks = []tick{{by: pluginhost.DefaultTimeout}}
			}
			c := runAdvancing(t, p, base, f.name, ticks, phase.OnRequestHeaders)
			outcome(t, c.results[0], filter.CannotDecide, f.code)
			if f.log != "" && !logged(c.logs, "onRequestHeaders: ", f.log) {
				t.Errorf("the guest logged %+v, want %q", c.logs, f.log)
			}
			outcome(t, run(t, p, "none", harness.Request{}, phase.OnRequestHeaders).results[0], filter.Continue, "")
		})
	}
}

// TestTypeScriptLoadFaults: a script that does so as it loads fails the
// activation, with what it logged.
func TestTypeScriptLoadFaults(t *testing.T) {
	const phases = "\nimport { CONTINUE } from \"@ruralz/pdk\";\nexport const onRequestHeaders = () => CONTINUE;\n"
	var scripts []script
	for _, f := range faults() {
		scripts = append(scripts, script{
			name: strings.ReplaceAll(f.name, " ", "-"), source: phases + f.statement + "\n",
			phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}, capabilities: []v1alpha1.Capability{v1alpha1.CapabilityLogWrite},
		})
	}
	modules := buildScripts(t, scripts...)
	for i, f := range faults() {
		t.Run(f.name, func(t *testing.T) {
			clk, base := newClock()
			done := make(chan error, 1)
			go func() {
				p, err := scripts[i].load(t, modules[scripts[i].name], clk)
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
			if f.log == "" {
				return
			}
			if failed, ok := errors.AsType[*harness.ActivationError](err); !ok || !logged(failed.Logs, "plugin.js: ", f.log) {
				t.Errorf("Load = %+v, want the guest's line of %q", err, f.log)
			}
		})
	}
}

// TestTypeScriptText: bodies, chunks and header values pass between the host
// and a script byte for byte, and as text by their UTF-8.
func TestTypeScriptText(t *testing.T) {
	s := script{
		name: "text",
		source: `
import {
  CONTINUE, Level, decodeText, encodeText, log, readChunk, replaceChunk, replaceRequestBody, replaceResponseBody,
  requestBody, requestHeader, requestHeaderBytes, responseBody, setRequestHeader,
} from "@ruralz/pdk";
import type { PhaseResult } from "@ruralz/pdk";

function report(key: string, value: unknown): void {
  log(Level.Info, key + "=" + String(value));
}

export function onRequestBody(): PhaseResult {
  const body = requestBody();
  switch (requestHeader("x-case")) {
    case "reversed":
      replaceRequestBody(body.reverse());
      break;
    case "upper case": {
      const text = decodeText(body);
      report("characters", [...text].length);
      replaceRequestBody(text.toUpperCase());
      break;
    }
    case "lone surrogate":
      replaceRequestBody("a\ud800b" + decodeText(encodeText("\udc00")));
      break;
    case "header":
      report("text", requestHeader("x-text"));
      report("latin", requestHeader("x-latin"));
      setRequestHeader("x-copy", requestHeaderBytes("x-latin") ?? "");
      setRequestHeader("x-euro", "€");
      break;
  }
  return CONTINUE;
}

export function onUpstreamResponseBody(): PhaseResult {
  replaceResponseBody(responseBody().map((b) => b ^ 0xff));
  return CONTINUE;
}

export function onChunk(): PhaseResult {
  const { data } = readChunk();
  replaceChunk(new Uint8Array([...data, 0, 255]));
  return CONTINUE;
}
`,
		capabilities: []v1alpha1.Capability{
			v1alpha1.CapabilityRequestBodyRead, v1alpha1.CapabilityRequestHeadersRead, v1alpha1.CapabilityResponseBodyRead,
			v1alpha1.CapabilityStreamRead, v1alpha1.CapabilityRequestHeadersWrite, v1alpha1.CapabilityRequestBodyWrite,
			v1alpha1.CapabilityResponseBodyWrite, v1alpha1.CapabilityStreamWrite, v1alpha1.CapabilityLogWrite,
		},
		phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestBody, v1alpha1.PhaseOnUpstreamResponseBody, v1alpha1.PhaseOnChunk},
	}
	p := s.start(t, buildScripts(t, s)[s.name])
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
		report     map[string]string
	}{
		{name: "1 MiB of every byte", c: "reversed", body: large, want: reversed},
		{name: "text beyond ASCII", c: "upper case", body: []byte("straße, naïve, 🦀\x00"), want: []byte("STRASSE, NAÏVE, 🦀\x00"), report: map[string]string{"characters": "17"}},
		{name: "text that is not UTF-8", c: "upper case", body: []byte("a\xffb"), want: []byte("A\ufffdB"), report: map[string]string{"characters": "3"}},
		{name: "an empty body", c: "upper case", body: []byte{}, want: []byte{}, report: map[string]string{"characters": "0"}},
		{name: "text that has no UTF-8", c: "lone surrogate", want: []byte("a\ufffdb\ufffd")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := run(t, p, tc.c, harness.Request{Body: tc.body}, phase.OnRequestBody)
			outcome(t, c.results[0], filter.Continue, "")
			if got := c.results[0].RequestBody; !bytes.Equal(got, tc.want) {
				t.Errorf("the body is %d bytes, %.60q, want %d, %.60q", len(got), got, len(tc.want), tc.want)
			}
			c.want(t, tc.report)
		})
	}
	t.Run("header values", func(t *testing.T) {
		c := run(t, p, "header", harness.Request{Header: http.Header{"X-Text": {"œuvre"}, "X-Latin": {"caf\xe9"}}}, phase.OnRequestBody)
		c.want(t, map[string]string{"text": "œuvre", "latin": "caf\ufffd"})
		if h := c.results[0].RequestHeader; h.Get("x-copy") != "caf\xe9" || h.Get("x-euro") != "€" {
			t.Errorf("request header = %q", h)
		}
	})
	t.Run("response body", func(t *testing.T) {
		c := run(t, p, "", harness.Request{Response: harness.Response{Body: large}}, phase.OnUpstreamResponseBody)
		outcome(t, c.results[0], filter.Continue, "")
		if got := c.results[0].ResponseBody; !bytes.Equal(got, inverted) {
			t.Errorf("the body is %d bytes, %.60q", len(got), got)
		}
	})
	t.Run("chunk", func(t *testing.T) {
		c := run(t, p, "", harness.Request{Chunk: every}, phase.OnChunk)
		outcome(t, c.results[0], filter.Continue, "")
		if got := c.results[0].Chunk; !bytes.Equal(got, append(bytes.Clone(every), 0, 255)) {
			t.Errorf("the chunk is %q", got)
		}
	})
}

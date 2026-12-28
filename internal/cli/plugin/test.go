// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/harness"
)

// testHelp is the paragraph of ruralz plugin test --help.
const testHelp = `Builds the Plugin project DIR, then runs the case files of its tests/
directory, format ruralz.plugintest.v1, on the same wazero host and limits
as ruralzd, each case a fresh Plugin with its config, secrets, clock and
State Store. Prints one line per case and a summary; exits 0 when every
case passed and 1 when any failed.`

// testCommand is one run of ruralz plugin test.
type testCommand struct {
	opts   Options
	output string
}

// Flags binds --output.
func (c *testCommand) Flags(f *command.Flags) { f.Output(&c.output, "text", "text", "json") }

// Run loads the cases, builds the project and runs every case.
func (c *testCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	p, err := c.opts.loadProject(ctx, sio, projectDir(args))
	if err != nil {
		return err
	}
	files, err := loadCases(ctx, sio, filepath.Join(p.Dir, "tests"))
	if err != nil {
		return err
	}
	b, err := build(ctx, sio, c.opts, p)
	if err != nil {
		return err
	}
	passed, total := 0, 0
	for _, f := range files {
		for _, tc := range f.cases {
			failures := c.runCase(ctx, p, b.module, tc)
			total++
			if len(failures) == 0 {
				passed++
			}
			if err := report(sio, c.output == "json", f, tc, failures); err != nil {
				return err
			}
		}
	}
	if c.output != "json" {
		_, _ = fmt.Fprintf(sio.Stdout, "%d/%d cases passed\n", passed, total)
	}
	if passed != total {
		return command.Negative()
	}
	return nil
}

// report prints one case's result: "PASS <file>: <case>" or "FAIL <file>:
// <case>: <failure>; ...", or its NDJSON object.
func report(sio command.IO, asJSON bool, f *caseFile, tc *pluginCase, failures []string) error {
	file := filepath.ToSlash(f.path)
	if asJSON {
		if failures == nil {
			failures = []string{}
		}
		return command.NewLineWriter(sio.Stdout).Object(map[string]any{"file": file, "name": f.name, "case": tc.name, "passed": len(failures) == 0, "failures": failures})
	}
	if len(failures) == 0 {
		_, _ = fmt.Fprintf(sio.Stdout, "PASS %s: %s\n", file, tc.name)
		return nil
	}
	_, _ = fmt.Fprintf(sio.Stdout, "FAIL %s: %s: %s\n", file, tc.name, strings.Join(failures, "; "))
	return nil
}

// runCase runs one case on a fresh Plugin: its Phases in order until one
// does not continue, as a Filter Chain stops at it, then the request's
// end; it returns the expectations the run missed. The guest's time starts
// at the case's and moves with the command's clock, on which the limits,
// the State Store timeout and latency run, real time as on a Node. When the
// Plugin did not activate, or the host failed its last call, the guest's log
// lines follow what the case missed.
func (c *testCommand) runCase(ctx context.Context, p *Project, module []byte, tc *pluginCase) []string {
	now := c.opts.clock().Now()
	if tc.time != nil {
		now = *tc.time
	}
	clk := harness.NewClock(now, c.opts.clock())
	st := harness.NewStateStore(clk)
	st.Delay(tc.state.latency)
	st.FailNext(tc.state.fail...)
	pl, err := harness.Load(ctx, harness.Options{
		Binary: module, Spec: specOf(p, ""), Config: tc.config, Secrets: tc.secrets, Clock: clk, State: st,
	})
	if err != nil {
		failures := []string{"the Plugin does not activate: " + err.Error()}
		if failed, ok := errors.AsType[*harness.ActivationError](err); ok {
			failures = append(failures, guestLog(failed.Logs)...)
		}
		return failures
	}
	defer pl.Close()
	for k, v := range tc.state.keys {
		pl.SetState(k, v)
	}
	before := len(pl.Logs())
	x := pl.NewRequest(tc.request)
	var last harness.Result
	for _, ph := range tc.phases {
		r, err := x.Call(ctx, ph)
		if err != nil {
			return []string{fmt.Sprintf("%s: %v", ph, err)}
		}
		last = r
		if r.Outcome != filter.Continue || r.EndStream {
			break
		}
	}
	x.Finish(ctx)
	logs := pl.Logs()[before:]
	failures := checkCase(tc.expect, last, logs)
	if len(failures) > 0 && last.Code != "" {
		failures = append(failures, guestLog(logs)...)
	}
	return failures
}

// guestLog returns the guest's lines among logs, each as a failure of its
// case: a Plugin whose activation or Phase call failed states the reason
// there, such as the error a script did not catch and where.
func guestLog(logs []harness.Log) []string {
	var out []string
	for _, l := range logs {
		if l.Text != "" {
			out = append(out, fmt.Sprintf("the guest logged %q", l.Text))
		}
	}
	return out
}

// resultName names an outcome as a case expects it.
func resultName(r harness.Result) string {
	switch {
	case r.EndStream:
		return resultEndStream
	case r.Outcome == filter.Respond:
		return resultRespond
	case r.Outcome == filter.CannotDecide:
		return resultCannotDecide
	default:
		return resultContinue
	}
}

// checkCase returns the expectations of e that r and logs miss.
func checkCase(e caseExpect, r harness.Result, logs []harness.Log) []string {
	var out []string
	if got := resultName(r); e.result != "" && got != e.result {
		out = append(out, fmt.Sprintf("result %s, want %s", got, e.result))
	}
	if e.code != nil && r.Code != *e.code {
		out = append(out, fmt.Sprintf("code %q, want %q", r.Code, *e.code))
	}
	if want := e.response; want != nil {
		if r.Response == nil {
			out = append(out, "no response, want one")
		} else {
			if want.status != 0 && r.Response.Status != want.status {
				out = append(out, fmt.Sprintf("response status %d, want %d", r.Response.Status, want.status))
			}
			if want.body != nil && string(r.Response.Body) != *want.body {
				out = append(out, fmt.Sprintf("response body %q, want %q", r.Response.Body, *want.body))
			}
		}
	}
	out = append(out, checkHeaders("request", r.RequestHeader, e.requestHeaders)...)
	out = append(out, checkHeaders("response", r.ResponseHeader, e.responseHeaders)...)
	for _, b := range []struct {
		what string
		got  []byte
		want *string
	}{{"request body", r.RequestBody, e.requestBody}, {"response body", r.ResponseBody, e.responseBody}, {"chunk", r.Chunk, e.chunk}} {
		if b.want != nil && string(b.got) != *b.want {
			out = append(out, fmt.Sprintf("%s %q, want %q", b.what, b.got, *b.want))
		}
	}
	for _, want := range e.logs {
		found := false
		for _, l := range logs {
			found = found || strings.Contains(l.Text, want)
		}
		if !found {
			out = append(out, fmt.Sprintf("no log line contains %q", want))
		}
	}
	return out
}

// checkHeaders compares the fields of h with want: a value is the field's
// values joined by ", ", nil its absence.
func checkHeaders(what string, h map[string][]string, want map[string]*string) []string {
	var out []string
	for name, w := range want {
		got := headerValues(h, name)
		switch {
		case w == nil && got != nil:
			out = append(out, fmt.Sprintf("%s header %s %q, want none", what, name, strings.Join(got, ", ")))
		case w != nil && strings.Join(got, ", ") != *w:
			out = append(out, fmt.Sprintf("%s header %s %q, want %q", what, name, strings.Join(got, ", "), *w))
		}
	}
	return out
}

// headerValues returns the values of the field name, matched without
// regard to case.
func headerValues(h map[string][]string, name string) []string {
	for k, vs := range h {
		if strings.EqualFold(k, name) {
			return vs
		}
	}
	return nil
}

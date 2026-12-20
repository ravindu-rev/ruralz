// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/harness"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestFormat marks a Plugin test case file.
const TestFormat = "ruralz.plugintest.v1"

// The Plugin test case format (docs/reference/01-cli-and-api-surface.md
// "Plugin test case format"): a file of tests/ with format
// ruralz.plugintest.v1, a name and cases. A case gives the plugin Policy's
// config, the values of the secrets its secretRefs name, the clock's time,
// the request, the upstream response, a chunk, the State Store's keys and
// injected failures and latency, and the Phases to run in order; and
// expects the outcome, its RZ code, the Plugin's response, the request and
// response after the run and text in the guest's logs.

// caseFile is one test case file.
type caseFile struct {
	path  string
	name  string
	cases []*pluginCase
}

// pluginCase is one case.
type pluginCase struct {
	name    string
	config  json.RawMessage
	secrets map[v1alpha1.SecretRef][]byte
	time    *time.Time
	request harness.Request
	state   caseState
	phases  []phase.Phase
	expect  caseExpect
}

// caseState is a case's State Store: guest keys and their integers, the
// failures of the next blocking calls and their latency.
type caseState struct {
	keys    map[string]int64
	fail    []*statestore.Error
	latency time.Duration
}

// caseExpect is a case's expectations; nil members expect nothing.
type caseExpect struct {
	result          string
	code            *string
	response        *expectResponse
	requestHeaders  map[string]*string
	responseHeaders map[string]*string
	requestBody     *string
	responseBody    *string
	chunk           *string
	logs            []string
}

// expectResponse is the Plugin's response a case expects.
type expectResponse struct {
	status int
	body   *string
}

// Results a case expects.
const (
	resultContinue     = "continue"
	resultRespond      = "respond"
	resultEndStream    = "endStream"
	resultCannotDecide = "cannotDecide"
)

// stateFailures are the State Store failures a case injects, by name.
func stateFailures() map[string]*statestore.Error {
	return map[string]*statestore.Error{"timeout": statestore.ErrTimeout, "failed": statestore.ErrFailed, "breakerOpen": statestore.ErrBreakerOpen}
}

// loadCases reads the case files under dir, recursively, *.yaml and *.yml
// in lexical path order, taking those of the format; every problem prints
// as "<file>:<line>:<column>: <message>" and exits 2, as does a directory
// with no case file.
func loadCases(ctx context.Context, sio command.IO, dir string) ([]*caseFile, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			if ext := strings.ToLower(filepath.Ext(p)); ext == ".yaml" || ext == ".yml" {
				paths = append(paths, p)
			}
		}
		return nil
	})
	if err != nil {
		return nil, command.NoResultf("cannot read the Plugin tests %s: %w", dir, err)
	}
	slices.Sort(paths)
	var files []*caseFile
	var probs problems
	for _, p := range paths {
		f, err := readCaseFile(ctx, p, &probs)
		if err != nil {
			return nil, err
		}
		if f != nil {
			files = append(files, f)
		}
	}
	if err := probs.report(sio); err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, command.NoResultf("no %s case file in %s", TestFormat, dir)
	}
	return files, nil
}

// readCaseFile reads path: nil when it is YAML of another format.
func readCaseFile(ctx context.Context, path string, probs *problems) (*caseFile, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: a case file under the project's tests directory.
	if err != nil {
		return nil, command.NoResultf("cannot read %s: %w", path, err)
	}
	docs, ds, err := profile.Parse(ctx, data, 0, path, profile.FormatYAML, profile.Options{})
	if err != nil {
		return nil, err
	}
	for _, d := range ds {
		*probs = append(*probs, fmt.Sprintf("%s:%d:%d: %s", path, d.Line, d.Column, d.Message))
	}
	if len(ds) > 0 || len(docs) != 1 || docs[0].Root == nil || docs[0].Root.Kind != tree.KindMap {
		return nil, nil
	}
	root := docs[0].Root
	if v, ok := root.Get("format"); !ok || v.Kind != tree.KindString || v.Text != TestFormat {
		return nil, nil
	}
	f := &caseFile{path: path}
	d := caseDecoder{file: path, probs: probs}
	for _, m := range root.Members {
		switch m.Key {
		case "format":
		case "name":
			f.name = d.str(m)
		case "cases":
			if m.Value.Kind != tree.KindList || len(m.Value.Items) == 0 {
				d.fail(m.Value.Pos, "cases must be a list of at least one case")
				continue
			}
			for _, it := range m.Value.Items {
				if c := d.testCase(it); c != nil {
					f.cases = append(f.cases, c)
				}
			}
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
	d.require(root, "name", "cases")
	return f, nil
}

// caseDecoder decodes one case file, adding its problems.
type caseDecoder struct {
	file  string
	probs *problems
}

func (d caseDecoder) fail(pos tree.Pos, format string, args ...any) {
	d.probs.add(d.file, pos, format, args...)
}

func (d caseDecoder) require(n *tree.Node, names ...string) {
	for _, name := range names {
		if _, ok := n.Get(name); !ok {
			d.fail(n.Pos, "%s is required", name)
		}
	}
}

// str returns m's non-empty string value.
func (d caseDecoder) str(m tree.Member) string {
	if m.Value.Kind != tree.KindString || m.Value.Text == "" {
		d.fail(m.Value.Pos, "%s must be a non-empty string", m.Key)
		return ""
	}
	return m.Value.Text
}

// text returns m's string value, which may be empty.
func (d caseDecoder) text(m tree.Member) *string {
	if m.Value.Kind != tree.KindString {
		d.fail(m.Value.Pos, "%s must be a string", m.Key)
		return nil
	}
	v := m.Value.Text
	return &v
}

// object checks that n is an object, naming what for a problem.
func (d caseDecoder) object(n *tree.Node, what string) bool {
	if n.Kind != tree.KindMap {
		d.fail(n.Pos, "%s must be an object", what)
		return false
	}
	return true
}

// testCase decodes one case.
func (d caseDecoder) testCase(n *tree.Node) *pluginCase {
	if !d.object(n, "a case") {
		return nil
	}
	c := &pluginCase{request: harness.Request{Method: http.MethodGet, Scheme: "https", Host: "plugin.test", Path: "/", Header: http.Header{}}}
	for _, m := range n.Members {
		switch m.Key {
		case "name":
			c.name = d.str(m)
		case "config":
			if d.object(m.Value, "config") {
				c.config, _ = json.Marshal(m.Value.JSONValue())
			}
		case "secrets":
			c.secrets = d.secrets(m.Value)
		case "time":
			if t, err := time.Parse(time.RFC3339, m.Value.Text); m.Value.Kind != tree.KindString || err != nil {
				d.fail(m.Value.Pos, "time must be an RFC 3339 time")
			} else {
				c.time = &t
			}
		case "request":
			d.request(m.Value, &c.request)
		case "response":
			d.response(m.Value, &c.request.Response)
		case "chunk":
			d.chunk(m.Value, &c.request)
		case "state":
			d.state(m.Value, &c.state)
		case "phases":
			c.phases = d.phases(m.Value)
		case "expect":
			d.expect(m.Value, &c.expect)
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
	d.require(n, "name", "phases", "expect")
	return c
}

// secrets decodes the secret values: "provider:name" or
// "provider:name#key", as Bundles print a secretRef, to strings.
func (d caseDecoder) secrets(n *tree.Node) map[v1alpha1.SecretRef][]byte {
	if !d.object(n, "secrets") {
		return nil
	}
	out := map[v1alpha1.SecretRef][]byte{}
	for _, m := range n.Members {
		provider, rest, ok := strings.Cut(m.Key, ":")
		name, key, _ := strings.Cut(rest, "#")
		if !ok || provider == "" || name == "" {
			d.fail(m.KeyPos, "secret %q is no provider:name or provider:name#key reference", m.Key)
			continue
		}
		v := d.text(m)
		if v == nil {
			continue
		}
		out[v1alpha1.SecretRef{Provider: v1alpha1.SecretProvider(provider), Name: name, Key: key}] = []byte(*v)
	}
	return out
}

// request decodes the request.
func (d caseDecoder) request(n *tree.Node, r *harness.Request) {
	if !d.object(n, "request") {
		return
	}
	for _, m := range n.Members {
		switch m.Key {
		case "method":
			r.Method = d.str(m)
		case "path":
			if v := d.str(m); v != "" && !strings.HasPrefix(v, "/") {
				d.fail(m.Value.Pos, "path must start with /")
			} else {
				r.Path, r.RawQuery, _ = strings.Cut(v, "?")
			}
		case "host":
			r.Host = d.str(m)
		case "headers":
			r.Header = d.headers(m.Value)
		case "body":
			if v := d.text(m); v != nil {
				r.Body = []byte(*v)
			}
		case "source":
			if ap, err := netip.ParseAddrPort(m.Value.Text); m.Value.Kind != tree.KindString || err != nil {
				d.fail(m.Value.Pos, "source must be an address and port, such as 192.0.2.7:4242")
			} else {
				r.Source = ap
			}
		case "route":
			r.Route = d.str(m)
		case "consumer":
			r.Consumer = d.consumer(m.Value)
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
}

// headers decodes a headers object of strings.
func (d caseDecoder) headers(n *tree.Node) http.Header {
	h := http.Header{}
	if !d.object(n, "headers") {
		return h
	}
	for _, m := range n.Members {
		if v := d.text(m); v != nil {
			h.Add(m.Key, *v)
		}
	}
	return h
}

// consumer decodes the request's Consumer.
func (d caseDecoder) consumer(n *tree.Node) *harness.Consumer {
	if !d.object(n, "consumer") {
		return nil
	}
	c := &harness.Consumer{}
	for _, m := range n.Members {
		switch m.Key {
		case "name":
			c.Name = d.str(m)
		case "tier":
			c.Tier = d.str(m)
		case "method":
			c.Method = d.str(m)
		case "tags":
			if m.Value.Kind != tree.KindList {
				d.fail(m.Value.Pos, "tags must be a list of strings")
				continue
			}
			for _, it := range m.Value.Items {
				c.Tags = append(c.Tags, it.Text)
			}
		case "claims":
			if d.object(m.Value, "claims") {
				c.Claims, _ = json.Marshal(m.Value.JSONValue())
			}
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
	d.require(n, "name")
	return c
}

// response decodes the upstream response.
func (d caseDecoder) response(n *tree.Node, r *harness.Response) {
	if !d.object(n, "response") {
		return
	}
	for _, m := range n.Members {
		switch m.Key {
		case "status":
			r.Status = d.status(m)
		case "headers":
			r.Header = d.headers(m.Value)
		case "body":
			if v := d.text(m); v != nil {
				r.Body = []byte(*v)
			}
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
}

// status returns m's HTTP status, an integer from 100 to 599.
func (d caseDecoder) status(m tree.Member) int {
	var code int
	if _, err := fmt.Sscanf(m.Value.Text, "%d", &code); m.Value.Kind != tree.KindInt || err != nil || code < 100 || code > 599 {
		d.fail(m.Value.Pos, "%s must be an integer from 100 to 599", m.Key)
		return 0
	}
	return code
}

// chunk decodes the onChunk chunk: its data and direction.
func (d caseDecoder) chunk(n *tree.Node, r *harness.Request) {
	if !d.object(n, "chunk") {
		return
	}
	for _, m := range n.Members {
		switch m.Key {
		case "data":
			if v := d.text(m); v != nil {
				r.Chunk = []byte(*v)
			}
		case "toClient":
			if m.Value.Kind != tree.KindBool {
				d.fail(m.Value.Pos, "toClient must be true or false")
				continue
			}
			r.ChunkToClient = m.Value.Bool
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
}

// state decodes the State Store.
func (d caseDecoder) state(n *tree.Node, s *caseState) {
	if !d.object(n, "state") {
		return
	}
	for _, m := range n.Members {
		switch m.Key {
		case "keys":
			if !d.object(m.Value, "keys") {
				continue
			}
			s.keys = map[string]int64{}
			for _, k := range m.Value.Members {
				var v int64
				if _, err := fmt.Sscanf(k.Value.Text, "%d", &v); k.Value.Kind != tree.KindInt || err != nil {
					d.fail(k.Value.Pos, "state key %s must hold an integer", k.Key)
					continue
				}
				s.keys[k.Key] = v
			}
		case "fail":
			if m.Value.Kind != tree.KindList {
				d.fail(m.Value.Pos, "fail must be a list of timeout, failed or breakerOpen")
				continue
			}
			for _, it := range m.Value.Items {
				e, ok := stateFailures()[it.Text]
				if !ok {
					d.fail(it.Pos, "%q is no State Store failure: timeout, failed or breakerOpen", it.Text)
					continue
				}
				s.fail = append(s.fail, e)
			}
		case "latency":
			if v, err := time.ParseDuration(m.Value.Text); m.Value.Kind != tree.KindString || err != nil || v < 0 {
				d.fail(m.Value.Pos, "latency must be a duration, such as 50ms")
			} else {
				s.latency = v
			}
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
}

// phases decodes the Phases to run, in order.
func (d caseDecoder) phases(n *tree.Node) []phase.Phase {
	if n.Kind != tree.KindList || len(n.Items) == 0 {
		d.fail(n.Pos, "phases must be a list of at least one Phase")
		return nil
	}
	var out []phase.Phase
	for _, it := range n.Items {
		p, ok := phase.Parse(v1alpha1.Phase(it.Text))
		if it.Kind != tree.KindString || !ok {
			d.fail(it.Pos, "%q is no Phase", it.Text)
			continue
		}
		out = append(out, p)
	}
	return out
}

// expect decodes the expectations: at least one.
func (d caseDecoder) expect(n *tree.Node, e *caseExpect) {
	if n.Kind != tree.KindMap || len(n.Members) == 0 {
		d.fail(n.Pos, "expect must be an object with at least one expectation")
		return
	}
	for _, m := range n.Members {
		switch m.Key {
		case "result":
			switch v := m.Value.Text; v {
			case resultContinue, resultRespond, resultEndStream, resultCannotDecide:
				e.result = v
			default:
				d.fail(m.Value.Pos, "result must be continue, respond, endStream or cannotDecide")
			}
		case "code":
			e.code = d.text(m)
		case "response":
			if !d.object(m.Value, "response") {
				continue
			}
			e.response = &expectResponse{}
			for _, r := range m.Value.Members {
				switch r.Key {
				case "status":
					e.response.status = d.status(r)
				case "body":
					e.response.body = d.text(r)
				default:
					d.fail(r.KeyPos, "unknown field %q", r.Key)
				}
			}
		case "requestHeaders":
			e.requestHeaders = d.expectHeaders(m.Value)
		case "responseHeaders":
			e.responseHeaders = d.expectHeaders(m.Value)
		case "requestBody":
			e.requestBody = d.text(m)
		case "responseBody":
			e.responseBody = d.text(m)
		case "chunk":
			e.chunk = d.text(m)
		case "logs":
			if m.Value.Kind != tree.KindList {
				d.fail(m.Value.Pos, "logs must be a list of strings")
				continue
			}
			for _, it := range m.Value.Items {
				e.logs = append(e.logs, it.Text)
			}
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
}

// expectHeaders decodes expected headers: a string is the field's values
// joined by ", ", null its absence.
func (d caseDecoder) expectHeaders(n *tree.Node) map[string]*string {
	if !d.object(n, "headers") {
		return nil
	}
	out := map[string]*string{}
	for _, m := range n.Members {
		switch m.Value.Kind {
		case tree.KindNull:
			out[m.Key] = nil
		case tree.KindString:
			v := m.Value.Text
			out[m.Key] = &v
		default:
			d.fail(m.Value.Pos, "header %s must be a string, or null for its absence", m.Key)
		}
	}
	return out
}

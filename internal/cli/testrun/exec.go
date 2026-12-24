// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// RequestTimeout bounds each case's request and response: 30 s (target).
const RequestTimeout = 30 * time.Second

// target is where cases are sent: a base URL, whose path the case path
// joins, and the client sending them.
type target struct {
	base   *url.URL
	client *http.Client
}

// newTarget returns the target of base; proxies applies the proxy
// variables, which a loopback child never takes. Redirects are never
// followed, and https is verified against the system roots.
func newTarget(base *url.URL, proxies bool) *target {
	tr := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // the standard library's default transport
	tr.Proxy = nil
	if proxies {
		tr.Proxy = http.ProxyFromEnvironment
	}
	return &target{base: base, client: &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// result is one case's outcome.
type result struct {
	File     string   `json:"file"`
	Name     string   `json:"name"`
	Case     string   `json:"case"`
	Passed   bool     `json:"passed"`
	Failures []string `json:"failures"`
	// Revision and TestDigest are set with --bundle.
	Revision   string `json:"revision,omitempty"`
	TestDigest string `json:"testDigest,omitempty"`
}

// run sends the cases of files one at a time, in file and case order,
// and reports each; it returns the number of failed cases.
func (t *target) run(ctx context.Context, files []*caseFile, report func(result) error) (int, error) {
	failed := 0
	for _, f := range files {
		for _, c := range f.cases {
			if err := ctx.Err(); err != nil {
				return failed, err
			}
			fails := t.runCase(ctx, c)
			if ctx.Err() != nil {
				return failed, ctx.Err()
			}
			if len(fails) > 0 {
				failed++
			}
			if err := report(result{File: f.path, Name: f.name, Case: c.name, Passed: len(fails) == 0, Failures: fails}); err != nil {
				return failed, err
			}
		}
	}
	return failed, nil
}

// runCase sends c and returns its failures; none when it passed. What
// comes once RequestTimeout has passed never passes a case: a server that
// sees its client leave may answer with an empty 200 or end a body as if it
// were whole.
func (t *target) runCase(ctx context.Context, c *testCase) []string {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	req, err := t.newRequest(ctx, c)
	if err != nil {
		return []string{err.Error()}
	}
	resp, err := t.client.Do(req)
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		err = ctx.Err()
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return []string{"no response within " + command.FormatDuration(RequestTimeout)}
		}
		return []string{"request failed: " + err.Error()}
	}
	var body []byte
	if c.exp.hasJSON || c.exp.bodyContains != nil {
		if body, err = io.ReadAll(resp.Body); err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return []string{"reading the response body failed: " + err.Error()}
		}
	}
	return match(c.exp, resp, body)
}

// newRequest builds c's request: the case path joined with the base's
// path, its headers, a host header setting the Host field, a {file:
// PATH} value read now without one final newline, and its body, a json
// one setting Content-Type: application/json unless a header sets it.
func (t *target) newRequest(ctx context.Context, c *testCase) (*http.Request, error) {
	u, err := url.Parse(strings.TrimSuffix(t.base.String(), "/") + c.req.path)
	if err != nil {
		return nil, fmt.Errorf("path %q does not form a URL: %w", c.req.path, err)
	}
	var body io.Reader = http.NoBody
	switch {
	case c.req.body != nil:
		body = strings.NewReader(*c.req.body)
	case c.req.hasJSON:
		b, err := json.Marshal(c.req.json)
		if err != nil {
			return nil, fmt.Errorf("request json: %w", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, c.req.method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	for _, h := range c.req.headers {
		v := h.value
		if h.file != "" {
			b, err := readLocal(h.dir, h.file)
			if err != nil {
				return nil, fmt.Errorf("header %s: %w", h.name, err)
			}
			v = string(bytes.TrimSuffix(bytes.TrimSuffix(b, []byte("\n")), []byte("\r")))
		}
		if strings.EqualFold(h.name, "host") {
			req.Host = v
			continue
		}
		req.Header.Add(canonical(h), v)
	}
	if c.req.hasJSON && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// readLocal reads the local path name under dir through an os.Root, so
// neither .. nor a symbolic link reaches a file outside dir.
func readLocal(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(name)
}

// match returns the failures of resp and its body against e: the status
// exact, each header the field's values joined by ", ", json a subset of
// the decoded body, bodyContains a substring.
func match(e expect, resp *http.Response, body []byte) []string {
	var fails []string
	if e.status != 0 && resp.StatusCode != e.status {
		fails = append(fails, fmt.Sprintf("status %d, want %d", resp.StatusCode, e.status))
	}
	for _, h := range e.headers {
		vals := resp.Header.Values(canonical(h))
		if len(vals) == 0 {
			fails = append(fails, fmt.Sprintf("header %s missing, want %q", h.name, h.value))
			continue
		}
		if got := strings.Join(vals, ", "); got != h.value {
			fails = append(fails, fmt.Sprintf("header %s is %q, want %q", h.name, got, h.value))
		}
	}
	if e.hasJSON {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		var got any
		if err := dec.Decode(&got); err != nil || dec.More() {
			fails = append(fails, "body is not one JSON value")
		} else {
			fails = append(fails, subset("json", e.json, got)...)
		}
	}
	if e.bodyContains != nil && !bytes.Contains(body, []byte(*e.bodyContains)) {
		fails = append(fails, fmt.Sprintf("body does not contain %q", *e.bodyContains))
	}
	return fails
}

// subset returns where got differs from want at path: an object holds
// each member of want, matching; an array has want's length, each element
// matching; numbers compare by value; any other value is equal.
func subset(path string, want, got any) []string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s is %s, want an object", path, kindOf(got))}
		}
		var fails []string
		keys := make([]string, 0, len(w))
		for k := range w {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			gv, ok := g[k]
			if !ok {
				fails = append(fails, fmt.Sprintf("%s.%s missing", path, k))
				continue
			}
			fails = append(fails, subset(path+"."+k, w[k], gv)...)
		}
		return fails
	case []any:
		g, ok := got.([]any)
		if !ok {
			return []string{fmt.Sprintf("%s is %s, want an array", path, kindOf(got))}
		}
		if len(g) != len(w) {
			return []string{fmt.Sprintf("%s has %d elements, want %d", path, len(g), len(w))}
		}
		var fails []string
		for i := range w {
			fails = append(fails, subset(path+"["+strconv.Itoa(i)+"]", w[i], g[i])...)
		}
		return fails
	case json.Number:
		g, ok := got.(json.Number)
		if !ok || !sameNumber(w, g) {
			return []string{fmt.Sprintf("%s is %s, want %s", path, text(got), w)}
		}
		return nil
	default:
		if want != got {
			return []string{fmt.Sprintf("%s is %s, want %s", path, text(got), text(want))}
		}
		return nil
	}
}

// sameNumber compares two JSON numbers by value.
func sameNumber(a, b json.Number) bool {
	x, okA := new(big.Rat).SetString(string(a))
	y, okB := new(big.Rat).SetString(string(b))
	return okA && okB && x.Cmp(y) == 0
}

// kindOf names the JSON type of v.
func kindOf(v any) string {
	switch v.(type) {
	case map[string]any:
		return "an object"
	case []any:
		return "an array"
	case string:
		return "a string"
	case json.Number:
		return "a number"
	case bool:
		return "a boolean"
	default:
		return "null"
	}
}

// text returns v in JSON.
func text(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return kindOf(v)
	}
	return string(b)
}

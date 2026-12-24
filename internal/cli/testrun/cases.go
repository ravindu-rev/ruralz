// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

// Format marks a case file.
const Format = "ruralz.test.v1"

// caseFile is one case file: its path, name and cases.
type caseFile struct {
	path  string
	name  string
	cases []*testCase
}

// testCase is one request and its expected response.
type testCase struct {
	name string
	req  request
	exp  expect
}

// request is a case's request.
type request struct {
	method, path string
	headers      []header
	// body is the raw body, json the JSON one; at most one is set.
	body    *string
	json    any
	hasJSON bool
}

// header is a request header field, its value literal or read at run
// time from file, a local path under dir, the case file's directory.
type header struct {
	name, value, file, dir string
}

// expect is a case's expectations.
type expect struct {
	status       int
	headers      []header
	json         any
	hasJSON      bool
	bodyContains *string
}

// problems collects the problems of the case files, each
// "<file>:<line>:<column>: <message>".
type problems []string

func (p *problems) add(file string, pos tree.Pos, format string, args ...any) {
	*p = append(*p, fmt.Sprintf("%s:%d:%d: %s", file, pos.Line, pos.Column, fmt.Sprintf(format, args...)))
}

// loadCases expands args, files and directories, into case files: a
// directory read recursively for *.yaml and *.yml files in lexical path
// order, taking those whose format is ruralz.test.v1, and a named file,
// which must be one. Every problem is printed and exits 2 before any case
// runs, as do arguments naming no case file.
func loadCases(ctx context.Context, sio command.IO, args []string) ([]*caseFile, error) {
	var files []*caseFile
	var probs problems
	for _, arg := range args {
		fi, err := os.Stat(arg)
		if err != nil {
			return nil, command.NoResultf("cannot read %s: %w", arg, err)
		}
		if !fi.IsDir() {
			if !fi.Mode().IsRegular() {
				return nil, command.NoResultf("cannot read %s: neither a directory nor a regular file", arg)
			}
			f, ok, err := readCaseFile(ctx, arg, &probs)
			if err != nil {
				return nil, err
			}
			if !ok {
				probs.add(arg, tree.Pos{Line: 1, Column: 1}, "not a case file: format is not %s", Format)
				continue
			}
			files = append(files, f)
			continue
		}
		var paths []string
		err = filepath.WalkDir(arg, func(p string, d fs.DirEntry, err error) error {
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
			return nil, command.NoResultf("cannot read %s: %w", arg, err)
		}
		slices.Sort(paths)
		for _, p := range paths {
			f, ok, err := readCaseFile(ctx, p, &probs)
			if err != nil {
				return nil, err
			}
			if ok {
				files = append(files, f)
			}
		}
	}
	if len(probs) > 0 {
		for _, p := range probs {
			_, _ = fmt.Fprintln(sio.Stderr, p)
		}
		return nil, command.Exit(command.ExitNoResult)
	}
	if len(files) == 0 {
		return nil, command.NoResultf("no %s case file in %s", Format, strings.Join(args, ", "))
	}
	return files, nil
}

// readCaseFile reads path: ok false when it is YAML without the case
// file format, which a directory skips; a file that does not parse, or a
// case file breaking the format, adds its problems.
func readCaseFile(ctx context.Context, path string, probs *problems) (*caseFile, bool, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: a case file the user names or one under a directory they name
	if err != nil {
		return nil, false, command.NoResultf("cannot read %s: %w", path, err)
	}
	docs, ds, err := profile.Parse(ctx, data, 0, path, profile.FormatYAML, profile.Options{})
	if err != nil {
		return nil, false, err
	}
	if len(ds) > 0 {
		for _, d := range ds {
			*probs = append(*probs, fmt.Sprintf("%s:%d:%d: %s", path, d.Line, d.Column, d.Message))
		}
		return nil, true, nil
	}
	if len(docs) != 1 || docs[0].Root == nil || docs[0].Root.Kind != tree.KindMap {
		return nil, false, nil
	}
	root := docs[0].Root
	if v, ok := root.Get("format"); !ok || v.Kind != tree.KindString || v.Text != Format {
		return nil, false, nil
	}
	f := &caseFile{path: path}
	d := decoder{file: path, probs: probs}
	for _, m := range root.Members {
		switch m.Key {
		case "format":
		case "name":
			f.name = d.str(m, true)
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
	return f, true, nil
}

// decoder decodes one case file, adding its problems.
type decoder struct {
	file  string
	probs *problems
}

func (d decoder) fail(pos tree.Pos, format string, args ...any) {
	d.probs.add(d.file, pos, format, args...)
}

// require reports each name n lacks.
func (d decoder) require(n *tree.Node, names ...string) {
	for _, name := range names {
		if _, ok := n.Get(name); !ok {
			d.fail(n.Pos, "%s is required", name)
		}
	}
}

// str returns m's string value; nonEmpty refuses "".
func (d decoder) str(m tree.Member, nonEmpty bool) string {
	if m.Value.Kind != tree.KindString || (nonEmpty && m.Value.Text == "") {
		d.fail(m.Value.Pos, "%s must be a non-empty string", m.Key)
		return ""
	}
	return m.Value.Text
}

// testCase decodes one case.
func (d decoder) testCase(n *tree.Node) *testCase {
	if n.Kind != tree.KindMap {
		d.fail(n.Pos, "a case must be an object")
		return nil
	}
	c := &testCase{}
	for _, m := range n.Members {
		switch m.Key {
		case "name":
			c.name = d.str(m, true)
		case "request":
			d.request(m.Value, &c.req)
		case "expect":
			d.expect(m.Value, &c.exp)
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
	d.require(n, "name", "request", "expect")
	return c
}

// request decodes a case's request.
func (d decoder) request(n *tree.Node, r *request) {
	if n.Kind != tree.KindMap {
		d.fail(n.Pos, "request must be an object")
		return
	}
	for _, m := range n.Members {
		switch m.Key {
		case "method":
			if r.method = d.str(m, true); r.method != "" && !token(r.method) {
				d.fail(m.Value.Pos, "method %q is not an HTTP method token", r.method)
			}
		case "path":
			if r.path = d.str(m, true); r.path != "" && !strings.HasPrefix(r.path, "/") {
				d.fail(m.Value.Pos, "path must start with /")
			}
		case "headers":
			r.headers = d.headers(m.Value, true)
		case "body":
			v := d.str(m, false)
			r.body = &v
		case "json":
			r.json, r.hasJSON = m.Value.JSONValue(), true
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
	d.require(n, "method", "path")
	if r.body != nil && r.hasJSON {
		d.fail(n.Pos, "a request holds at most one of body and json")
	}
}

// expect decodes a case's expectations: at least one.
func (d decoder) expect(n *tree.Node, e *expect) {
	if n.Kind != tree.KindMap || len(n.Members) == 0 {
		d.fail(n.Pos, "expect must be an object with any of status, headers, json and bodyContains")
		return
	}
	for _, m := range n.Members {
		switch m.Key {
		case "status":
			code, err := strconv.Atoi(m.Value.Text)
			if m.Value.Kind != tree.KindInt || err != nil || code < 100 || code > 599 {
				d.fail(m.Value.Pos, "status must be an integer from 100 to 599")
				continue
			}
			e.status = code
		case "headers":
			e.headers = d.headers(m.Value, false)
		case "json":
			e.json, e.hasJSON = m.Value.JSONValue(), true
		case "bodyContains":
			v := d.str(m, false)
			e.bodyContains = &v
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
}

// headers decodes a headers object: names are field-name tokens; values
// strings, or, when files is set, {file: PATH} relative to the case file.
func (d decoder) headers(n *tree.Node, files bool) []header {
	if n.Kind != tree.KindMap {
		d.fail(n.Pos, "headers must be an object")
		return nil
	}
	out := make([]header, 0, len(n.Members))
	for _, m := range n.Members {
		if !token(m.Key) {
			d.fail(m.KeyPos, "header name %q is not a field-name token", m.Key)
			continue
		}
		v := m.Value
		switch {
		case v.Kind == tree.KindString:
			out = append(out, header{name: m.Key, value: v.Text})
		case files && v.Kind == tree.KindMap && len(v.Members) == 1 && v.Members[0].Key == "file" &&
			v.Members[0].Value.Kind == tree.KindString && v.Members[0].Value.Text != "":
			// A case file reads only files beside it, so one from an
			// untrusted change cannot send the runner's own files to
			// the target.
			p := filepath.FromSlash(v.Members[0].Value.Text)
			if !filepath.IsLocal(p) {
				d.fail(v.Members[0].Value.Pos, "header %s file must be a path inside the case file's directory", m.Key)
				continue
			}
			out = append(out, header{name: m.Key, file: p, dir: filepath.Dir(d.file)})
		case files:
			d.fail(v.Pos, "header %s must be a string or {file: PATH}", m.Key)
		default:
			d.fail(v.Pos, "header %s must be a string", m.Key)
		}
	}
	return out
}

// token reports an RFC 9110 token, the form of a method and a field name.
func token(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// canonical returns h's name in its canonical MIME form.
func canonical(h header) string { return http.CanonicalHeaderKey(h.name) }

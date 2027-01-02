// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"context"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Format marks a case file.
const Format = "ruralz.test.v1"

// caseFile is one case file: its path, name and cases.
type caseFile struct {
	path  string
	name  string
	cases []*testCase
}

// testCase is one exchange with the target and what is expected of it.
type testCase struct {
	name string
	// protocol is what the case speaks, and repeat how many times it runs. pos
	// is where the case says its protocol, or where a case starts that does not.
	protocol protocol
	pos      tree.Pos
	repeat   int
	// tls is how the case uses TLS; nil without it.
	tls *tlsFiles
	req request
	// steps are the messages of a WebSocket case, in order.
	steps []sessionStep
	exp   expect
}

// undescribed reports a gRPC case that sends or expects messages and names no
// descriptors: their types are those that a Bundle pins.
func (c *testCase) undescribed() bool {
	return c.protocol == protocolGRPC && c.req.descriptors == nil && len(c.req.messages)+len(c.exp.messages) > 0
}

// request is a case's request.
type request struct {
	// pos is where the request starts.
	pos          tree.Pos
	method, path string
	headers      []header
	// body is the raw body, json the JSON one; at most one is set.
	body    *string
	json    any
	hasJSON bool
	// messages are those a gRPC case sends, in the JSON form of Protocol
	// Buffers, and descriptors is the descriptor set that encodes them; nil
	// takes those the Bundle's Upstreams pin.
	messages    []any
	descriptors *localFile
	// subprotocols are those a WebSocket case offers, in this order.
	subprotocols []string
	// topic is the topic or subject to which an mqtt or a message case sends its
	// message. device is what the first says besides, and message what the second
	// does.
	topic   string
	device  deviceRequest
	message messageRequest
}

// localFile is a {file: PATH} value: a path inside the case file's
// directory, read when the case runs.
type localFile struct {
	// dir is the case file's directory, and name the path under it in the
	// platform's form.
	dir, name string
	// text is PATH as the case file has it.
	text string
}

// header is a header field, a header of a message or a trailer of a gRPC
// response, or another value of a request that may come from a file: it is literal
// or, in a request, the content of file.
type header struct {
	name, value string
	file        *localFile
}

// tlsFiles is a case's tls: the server name it sends and verifies, the CA
// certificates in place of the system roots, and the client certificate with
// its key.
type tlsFiles struct {
	pos           tree.Pos
	sni           string
	ca, cert, key *localFile
}

// sessionStep is one step of a WebSocket case: it sends its message or awaits
// it.
type sessionStep struct {
	send    bool
	message content
}

// content is the message of a step: a text message, given as text or json,
// or a binary one.
type content struct {
	// as is the member that gives it: text, json or base64.
	as    string
	text  string
	json  any
	bytes []byte
}

// expect is a case's expectations.
type expect struct {
	// status is the HTTP status; 0 leaves it unchecked.
	status       int
	headers      []header
	json         any
	hasJSON      bool
	bodyContains *string
	// grpcStatus is the status of a gRPC call, messages every message it
	// returns and trailers some of its trailers; nil leaves each unchecked,
	// and empty messages expect none.
	grpcStatus *int
	messages   []any
	trailers   []header
	// events are the first events of a stream.
	events []event
	// closeCode is the code with which the target closes a session after its
	// last step; 0 has the case close it.
	closeCode int
	// device is what an mqtt case expects of its listener, and message what a
	// message case expects to become of its message.
	device  deviceExpect
	message messageExpect
}

// event is what is expected of one event of a stream: nil fields are
// unchecked.
type event struct {
	event, id, data *string
	json            any
	hasJSON         bool
}

// problems collects the problems of the case files, each
// "<file>:<line>:<column>: <message>".
type problems []string

func (p *problems) add(file string, pos tree.Pos, format string, args ...any) {
	*p = append(*p, fmt.Sprintf("%s:%d:%d: %s", file, pos.Line, pos.Column, fmt.Sprintf(format, args...)))
}

// exit prints the problems, if any, each on one line that cannot drive the
// terminal, whoever wrote the case file, and returns the exit they are: 2,
// since no case runs with them.
func (p problems) exit(sio command.IO) error {
	if len(p) == 0 {
		return nil
	}
	for _, line := range p {
		_, _ = fmt.Fprintln(sio.Stderr, command.Printable(line))
	}
	return command.Exit(command.ExitNoResult)
}

// loadCases expands args, files and directories, into case files: a
// directory read recursively for *.yaml and *.yml files in lexical path
// order, taking those whose format is ruralz.test.v1, and a named file,
// which must be one. Every problem is printed and exits 2 before any case
// runs, as do arguments naming no case file. serves says what the build
// serves: a member or protocol it does not is a problem that names its tag.
func loadCases(ctx context.Context, sio command.IO, args []string, serves func(milestone.Item) bool) ([]*caseFile, error) {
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
			f, ok, err := readCaseFile(ctx, arg, &probs, serves)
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
			f, ok, err := readCaseFile(ctx, p, &probs, serves)
			if err != nil {
				return nil, err
			}
			if ok {
				files = append(files, f)
			}
		}
	}
	if err := probs.exit(sio); err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, command.NoResultf("no %s case file in %s", Format, strings.Join(args, ", "))
	}
	return files, nil
}

// readCaseFile reads path: ok false when it is YAML without the case
// file format, which a directory skips; a file that does not parse, or a
// case file breaking the format, adds its problems.
func readCaseFile(ctx context.Context, path string, probs *problems, serves func(milestone.Item) bool) (*caseFile, bool, error) {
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
	d := decoder{file: path, probs: probs, serves: serves}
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
	file   string
	probs  *problems
	serves func(milestone.Item) bool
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

// refuse reports the member m, which nothing decodes: one of members that
// p does not take, or an unknown one.
func (d decoder) refuse(m tree.Member, members []member, p protocol) {
	if why := misplaced(members, m.Key, p, d.serves); why != "" {
		d.fail(m.KeyPos, "%s", why)
		return
	}
	d.fail(m.KeyPos, "unknown field %q", m.Key)
}

// str returns m's string value; nonEmpty refuses "".
func (d decoder) str(m tree.Member, nonEmpty bool) string {
	if m.Value.Kind != tree.KindString || (nonEmpty && m.Value.Text == "") {
		d.fail(m.Value.Pos, "%s must be a non-empty string", m.Key)
		return ""
	}
	return m.Value.Text
}

// integer returns m's value, an integer from low to high; 0 and false for
// anything else.
func (d decoder) integer(m tree.Member, low, high int) (int, bool) {
	v, err := strconv.Atoi(m.Value.Text)
	if m.Value.Kind != tree.KindInt || err != nil || v < low || v > high {
		d.fail(m.Value.Pos, "%s must be an integer from %d to %d", m.Key, low, high)
		return 0, false
	}
	return v, true
}

// local decodes n, a {file: PATH} whose PATH is relative to the case file
// and stays inside its directory; what names the value, and form what it may
// be. A case file reads only files beside it, so one from an untrusted change
// cannot send the runner's own files to the target.
func (d decoder) local(n *tree.Node, what, form string) *localFile {
	v, ok := n.Get("file")
	if !ok || len(n.Members) != 1 || v.Kind != tree.KindString || v.Text == "" {
		d.fail(n.Pos, "%s must be %s", what, form)
		return nil
	}
	name := filepath.FromSlash(v.Text)
	if !filepath.IsLocal(name) {
		d.fail(v.Pos, "%s file must be a path inside the case file's directory", what)
		return nil
	}
	return &localFile{dir: filepath.Dir(d.file), name: name, text: v.Text}
}

// testCase decodes one case.
func (d decoder) testCase(n *tree.Node) *testCase {
	if n.Kind != tree.KindMap {
		d.fail(n.Pos, "a case must be an object")
		return nil
	}
	c := &testCase{repeat: 1, pos: n.Pos}
	// The protocol comes first: it decides what the other members hold,
	// wherever it stands among them. Without a protocol the build knows,
	// nothing says what they may hold.
	var known bool
	if c.protocol, known = d.protocol(n); !known {
		return nil
	}
	if v, ok := n.Get("protocol"); ok {
		c.pos = v.Pos
	}
	for _, m := range n.Members {
		if item := memberItems()[m.Key]; !d.serves(item) && m.Key != "protocol" {
			d.fail(m.KeyPos, "%s is %s", m.Key, item.Tag())
			continue
		}
		switch {
		case m.Key == "name":
			c.name = d.str(m, true)
		case m.Key == "protocol":
		case m.Key == "repeat":
			c.repeat, _ = d.integer(m, 1, maxRepeat)
		case m.Key == "tls" && c.protocol != protocolMessage:
			// Nothing connects for a message of an event source.
			c.tls = d.tls(m.Value)
		case m.Key == "request":
			d.request(m.Value, c.protocol, &c.req)
		case m.Key == "steps" && c.protocol == protocolWebSocket:
			c.steps = d.steps(m.Value)
		case m.Key == "expect":
			d.expect(m.Value, c.protocol, &c.exp)
		default:
			d.refuse(m, caseMembers(), c.protocol)
		}
	}
	d.require(n, "name", "request")
	if c.protocol == protocolHTTP {
		// The other protocols expect a status without an expect.
		d.require(n, "expect")
	}
	c.exp.defaults(c.protocol)
	switch {
	case c.protocol == protocolWebSocket && c.exp.status != http.StatusSwitchingProtocols && (c.steps != nil || c.exp.closeCode != 0):
		d.fail(n.Pos, "steps and closeCode need an open session, whose status is 101")
	case c.protocol == protocolMQTT:
		d.device(n, c)
	case c.protocol == protocolMessage:
		d.message(n, c)
	}
	return c
}

// protocol returns the protocol of the case n, http without one, and false
// for a value that is none. One that the build does not serve is a problem
// that names its tag, and still says what the case holds.
func (d decoder) protocol(n *tree.Node) (protocol, bool) {
	v, ok := n.Get("protocol")
	if !ok {
		return protocolHTTP, true
	}
	p := protocol(v.Text)
	item, known := protocolItems()[p]
	known = known && v.Kind == tree.KindString
	switch member := memberItems()["protocol"]; {
	case known && !d.serves(item):
		d.fail(v.Pos, "protocol %s is %s", p, item.Tag())
	case !d.serves(member):
		d.fail(v.Pos, "protocol is %s", member.Tag())
	case !known:
		d.fail(v.Pos, "protocol must be %s", joinWords(servedNames(protocols(), d.serves), "or"))
	}
	return p, known
}

// tls decodes a case's tls.
func (d decoder) tls(n *tree.Node) *tlsFiles {
	if n.Kind != tree.KindMap {
		d.fail(n.Pos, "tls must be an object")
		return nil
	}
	t := &tlsFiles{pos: n.Pos}
	for _, m := range n.Members {
		switch m.Key {
		case "sni":
			t.sni = d.str(m, true)
		case "caCertificate":
			t.ca = d.local(m.Value, m.Key, "{file: PATH}")
		case "clientCertificate":
			t.cert = d.local(m.Value, m.Key, "{file: PATH}")
		case "clientKey":
			t.key = d.local(m.Value, m.Key, "{file: PATH}")
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
	_, cert := n.Get("clientCertificate")
	if _, key := n.Get("clientKey"); cert != key {
		d.fail(n.Pos, "clientCertificate and clientKey must be set together")
	}
	return t
}

// request decodes the request of a case of p.
func (d decoder) request(n *tree.Node, p protocol, r *request) {
	if n.Kind != tree.KindMap {
		d.fail(n.Pos, "request must be an object")
		return
	}
	r.pos = n.Pos
	for _, m := range n.Members {
		if misplaced(requestMembers(), m.Key, p, d.serves) != "" {
			d.refuse(m, requestMembers(), p)
			continue
		}
		switch m.Key {
		case "method":
			if r.method = d.str(m, true); r.method != "" && !token(r.method) {
				d.fail(m.Value.Pos, "method %q is not an HTTP method token", r.method)
			}
		case "path":
			r.path = d.path(m, p)
		case "headers":
			if p.web() {
				r.headers = d.headers(m.Value, "header", true)
				d.handshake(m.Value, p)
				continue
			}
			r.headers = d.messageHeaders(m.Value, p)
		case "body":
			v := d.str(m, false)
			r.body = &v
		case "json":
			r.json, r.hasJSON = m.Value.JSONValue(), true
		case "messages":
			r.messages = d.messages(m)
		case "descriptors":
			r.descriptors = d.local(m.Value, m.Key, "{file: PATH}")
		case "subprotocols":
			r.subprotocols = d.subprotocols(m.Value)
		case "topic":
			r.topic = d.str(m, true)
		default:
			switch {
			case p == protocolMQTT && d.deviceRequest(m, &r.device):
			case p == protocolMessage && d.messageRequest(m, &r.message):
			default:
				d.refuse(m, requestMembers(), p)
			}
		}
	}
	if p == protocolHTTP || p == protocolSSE {
		d.require(n, "method")
	}
	if p.web() {
		d.require(n, "path")
	} else {
		d.require(n, "topic")
	}
	switch {
	case r.message.null && (r.body != nil || r.hasJSON):
		d.fail(n.Pos, "a request holds at most one of body, json and null")
	case r.body != nil && r.hasJSON:
		d.fail(n.Pos, "a request holds at most one of body and json")
	}
}

// path decodes the path of a request of p.
func (d decoder) path(m tree.Member, p protocol) string {
	path := d.str(m, true)
	switch {
	case path == "":
	case !strings.HasPrefix(path, "/"):
		d.fail(m.Value.Pos, "path must start with /")
	case p == protocolGRPC && !procedureRE().MatchString(path):
		d.fail(m.Value.Pos, "path must be /<package>.<Service>/<Method>")
	}
	return path
}

// procedureRE is the path of a gRPC method: its service with the package,
// which a service may lack, and its name.
func procedureRE() *regexp.Regexp {
	return regexp.MustCompile(`^/[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*/[A-Za-z_][A-Za-z0-9_]*$`)
}

// handshake refuses the headers of n that the handshake of a WebSocket case
// sets itself. A name that is no token is a problem of its own already.
func (d decoder) handshake(n *tree.Node, p protocol) {
	if p != protocolWebSocket || n.Kind != tree.KindMap {
		return
	}
	for _, m := range n.Members {
		switch name := strings.ToLower(m.Key); {
		case !token(name):
		case name == "sec-websocket-protocol":
			d.fail(m.KeyPos, "header %q is set by subprotocols", m.Key)
		case name == "connection", name == "upgrade", strings.HasPrefix(name, "sec-websocket-"):
			d.fail(m.KeyPos, "header %q is set by the WebSocket handshake", m.Key)
		}
	}
}

// messages decodes a list of messages in the JSON form of Protocol Buffers,
// which gives some message types a value that is no object. An empty list is
// not nil.
func (d decoder) messages(m tree.Member) []any {
	if m.Value.Kind != tree.KindList {
		d.fail(m.Value.Pos, "messages must be a list")
		return nil
	}
	out := make([]any, 0, len(m.Value.Items))
	for _, it := range m.Value.Items {
		out = append(out, it.JSONValue())
	}
	return out
}

// subprotocols decodes the subprotocols that a handshake offers: tokens, no
// two the same (RFC 6455 section 4.1).
func (d decoder) subprotocols(n *tree.Node) []string {
	if n.Kind != tree.KindList || len(n.Items) == 0 {
		d.fail(n.Pos, "subprotocols must be a list of at least one name")
		return nil
	}
	out := make([]string, 0, len(n.Items))
	for _, it := range n.Items {
		switch {
		case it.Kind != tree.KindString || !token(it.Text):
			d.fail(it.Pos, "a subprotocol must be a token")
		case slices.Contains(out, it.Text):
			d.fail(it.Pos, "subprotocol %q is listed twice", it.Text)
		default:
			out = append(out, it.Text)
		}
	}
	return out
}

// steps decodes the steps of a WebSocket case.
func (d decoder) steps(n *tree.Node) []sessionStep {
	if n.Kind != tree.KindList || len(n.Items) == 0 {
		d.fail(n.Pos, "steps must be a list of at least one step")
		return nil
	}
	out := make([]sessionStep, 0, len(n.Items))
	for _, it := range n.Items {
		if it.Kind != tree.KindMap || len(it.Members) != 1 || (it.Members[0].Key != "send" && it.Members[0].Key != "expect") {
			d.fail(it.Pos, "a step must be an object with either send or expect")
			continue
		}
		m := it.Members[0]
		if c, ok := d.content(m); ok {
			out = append(out, sessionStep{send: m.Key == "send", message: c})
		}
	}
	return out
}

// content decodes the message of a step.
func (d decoder) content(m tree.Member) (content, bool) {
	n := m.Value
	if n.Kind != tree.KindMap || len(n.Members) != 1 {
		d.fail(n.Pos, "%s must be an object with one of text, json and base64", m.Key)
		return content{}, false
	}
	v := n.Members[0]
	c := content{as: v.Key}
	switch v.Key {
	case "text":
		if v.Value.Kind != tree.KindString {
			d.fail(v.Value.Pos, "text must be a string")
			return content{}, false
		}
		c.text = v.Value.Text
	case "json":
		c.json = v.Value.JSONValue()
	case "base64":
		b, err := base64.StdEncoding.DecodeString(v.Value.Text)
		if v.Value.Kind != tree.KindString || err != nil {
			d.fail(v.Value.Pos, "base64 must be a string in standard base64 with padding")
			return content{}, false
		}
		c.bytes = b
	default:
		d.fail(v.KeyPos, "unknown field %q", v.Key)
		return content{}, false
	}
	return c, true
}

// expect decodes the expectations of a case of p: at least one.
func (d decoder) expect(n *tree.Node, p protocol, e *expect) {
	if n.Kind != tree.KindMap || len(n.Members) == 0 {
		d.fail(n.Pos, "expect must be an object with any of %s", joinWords(expectNames(p), "and"))
		return
	}
	for _, m := range n.Members {
		if misplaced(expectMembers(), m.Key, p, d.serves) != "" {
			d.refuse(m, expectMembers(), p)
			continue
		}
		switch m.Key {
		case "status":
			e.status, _ = d.integer(m, 100, 599)
		case "headers":
			e.headers = d.headers(m.Value, "header", false)
		case "json":
			e.json, e.hasJSON = m.Value.JSONValue(), true
		case "bodyContains":
			v := d.str(m, false)
			e.bodyContains = &v
		case "grpcStatus":
			if code, ok := d.integer(m, 0, maxGRPCStatus); ok {
				e.grpcStatus = &code
			}
		case "messages":
			e.messages = d.messages(m)
		case "trailers":
			e.trailers = d.headers(m.Value, "trailer", false)
		case "events":
			e.events = d.events(m.Value)
		case "closeCode":
			e.closeCode, _ = d.integer(m, minCloseCode, maxCloseCode)
		default:
			switch {
			case p == protocolMQTT && d.deviceExpect(m, &e.device):
			case p == protocolMessage && d.messageExpect(m, &e.message):
			default:
				d.refuse(m, expectMembers(), p)
			}
		}
	}
}

// Bounds of the numbers a case holds.
const (
	// maxRepeat is how many times a case runs at most (target).
	maxRepeat = 1000
	// maxGRPCStatus is the last status code of gRPC, UNAUTHENTICATED.
	maxGRPCStatus = 16
	// minCloseCode and maxCloseCode bound the close codes of RFC 6455
	// section 7.4.2.
	minCloseCode = 1000
	maxCloseCode = 4999
)

// defaults fills in the expectations that a case of p has without stating
// them: the status with which its exchange starts, and, for a gRPC call that
// is answered, status 0.
func (e *expect) defaults(p protocol) {
	if e.status == 0 {
		switch p {
		case protocolGRPC, protocolSSE:
			e.status = http.StatusOK
		case protocolWebSocket:
			e.status = http.StatusSwitchingProtocols
		case protocolHTTP, protocolMQTT, protocolMessage:
		}
	}
	if p == protocolGRPC && e.grpcStatus == nil && e.status == http.StatusOK {
		e.grpcStatus = new(int)
	}
}

// events decodes the events expected of a stream.
func (d decoder) events(n *tree.Node) []event {
	if n.Kind != tree.KindList || len(n.Items) == 0 {
		d.fail(n.Pos, "events must be a list of at least one event")
		return nil
	}
	out := make([]event, 0, len(n.Items))
	for _, it := range n.Items {
		if it.Kind != tree.KindMap {
			d.fail(it.Pos, "an event must be an object with any of event, id, data and json")
			continue
		}
		var e event
		for _, m := range it.Members {
			switch m.Key {
			case "event":
				e.event = d.field(m)
			case "id":
				e.id = d.field(m)
			case "data":
				e.data = d.field(m)
			case "json":
				e.json, e.hasJSON = m.Value.JSONValue(), true
			default:
				d.fail(m.KeyPos, "unknown field %q", m.Key)
			}
		}
		out = append(out, e)
	}
	return out
}

// field returns m's string value, which may be empty.
func (d decoder) field(m tree.Member) *string {
	if m.Value.Kind != tree.KindString {
		d.fail(m.Value.Pos, "%s must be a string", m.Key)
		return nil
	}
	return &m.Value.Text
}

// headers decodes an object of fields, each a header or a trailer as kind
// says: names are field-name tokens; values strings, or, when files is set,
// {file: PATH} relative to the case file.
func (d decoder) headers(n *tree.Node, kind string, files bool) []header {
	if n.Kind != tree.KindMap {
		d.fail(n.Pos, "%ss must be an object", kind)
		return nil
	}
	out := make([]header, 0, len(n.Members))
	for _, m := range n.Members {
		if !token(m.Key) {
			d.fail(m.KeyPos, "%s name %q is not a field-name token", kind, m.Key)
			continue
		}
		what := kind + " " + strconv.Quote(m.Key)
		switch {
		case files:
			if h := d.value(m, what); h != nil {
				out = append(out, *h)
			}
		case m.Value.Kind == tree.KindString:
			out = append(out, header{name: m.Key, value: m.Value.Text})
		default:
			d.fail(m.Value.Pos, "%s must be a string", what)
		}
	}
	return out
}

// value decodes the member m, which messages call what, a string or {file: PATH}; nil
// for anything else.
func (d decoder) value(m tree.Member, what string) *header {
	if m.Value.Kind == tree.KindString {
		return &header{name: m.Key, value: m.Value.Text}
	}
	f := d.local(m.Value, what, "a string or {file: PATH}")
	if f == nil {
		return nil
	}
	return &header{name: m.Key, file: f}
}

// messageHeaders decodes the headers of the message that a case of p sends. What they may
// hold is up to the protocol of the message: that of a device is known here, and that of a
// message case once the Bundle is there (readable).
func (d decoder) messageHeaders(n *tree.Node, p protocol) []header {
	if n.Kind != tree.KindMap {
		d.fail(n.Pos, "headers must be an object")
		return nil
	}
	out := make([]header, 0, len(n.Members))
	for _, m := range n.Members {
		if h := d.value(m, "header "+strconv.Quote(m.Key)); h != nil {
			out = append(out, *h)
		}
	}
	if p == protocolMQTT {
		d.carried(n, v1alpha1.UpstreamProtocolMQTT)
	}
	return out
}

// contentType is the header that says what the value of a message is. MQTT 5 has it as the
// property Content Type, of which a message has one.
const contentType = "content-type"

// carried reports the headers of n, an object, that no message of protocol can have.
func (d decoder) carried(n *tree.Node, protocol v1alpha1.UpstreamProtocol) {
	typed := false
	for _, m := range n.Members {
		if err := brokermsg.CheckHeader(protocol, m.Key, ""); err != nil {
			d.fail(m.KeyPos, "the name of header %q: %v", m.Key, err)
			continue
		}
		if protocol == v1alpha1.UpstreamProtocolMQTT && strings.EqualFold(m.Key, contentType) {
			if typed {
				d.fail(m.KeyPos, "header %q: a message has one Content Type", m.Key)
			}
			typed = true
		}
		if m.Value.Kind != tree.KindString {
			continue
		}
		if err := brokermsg.CheckHeader(protocol, m.Key, m.Value.Text); err != nil {
			d.fail(m.Value.Pos, "header %q: %v", m.Key, err)
		}
	}
}

// place returns where the object n has the member name, or where n is without it.
func place(n *tree.Node, name string) tree.Pos {
	if v, ok := n.Get(name); ok {
		return v.Pos
	}
	return n.Pos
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

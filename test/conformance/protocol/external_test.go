// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"encoding/xml"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// externalDoc is the document of the external suites.
const externalDoc = "docs/engineering/03-testing-and-quality-strategy.md#conformance-suites"

// externalGuard bounds one run of an external suite, a hang guard: h3spec
// waits 2 s for every error the Node does not send, all in all about 40 s.
const externalGuard = 5 * time.Minute

// externalCase is one case of an external suite's report.
type externalCase struct {
	// name is the case's name in the report, its section included.
	name string
	// passed is false for a case that failed or did not run; detail is what
	// the report says about it.
	passed bool
	detail string
}

// checkExternal judges the cases that the report of an external suite holds. A
// case that failed or did not run fails t unless excluded names it, with the
// reason, and an entry of excluded whose case passes, or is not in the report,
// is stale.
func checkExternal(t *testing.T, report string, cases []externalCase, excluded map[string]string) {
	t.Helper()
	if len(cases) == 0 {
		t.Fatalf("the report holds no case:\n%s", report)
	}
	left := maps.Clone(excluded)
	passed := 0
	for _, c := range cases {
		reason, ok := left[c.name]
		delete(left, c.name)
		switch {
		case c.passed && ok:
			t.Errorf("%q passes: take it off the list of excluded cases", c.name)
		case c.passed:
			passed++
		case ok:
			t.Logf("excluded: %q: %s", c.name, reason)
		default:
			t.Errorf("%q: %s", c.name, c.detail)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(left)) {
		t.Errorf("the excluded case %q is not in the report", name)
	}
	t.Logf("%d of %d cases passed", passed, len(cases))
}

// externalTool returns the path of an external suite's client, name, after a
// check that it is the version which scripts/install-tools.sh pins in the
// variable pin: the list of excluded cases holds for that one. It skips t
// without the client, which has no release for some platforms.
func externalTool(t testing.TB, name, pin, versionFlag string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is not installed (make tools installs the pinned release into bin/, on the platforms it has one for)", name)
	}
	root, err := binaries.RepoRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(filepath.Join(root, "scripts", "install-tools.sh")) //nolint:gosec // G304: the repository's own script.
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^` + pin + `=(\S+)$`).FindSubmatch(script)
	if m == nil {
		t.Fatalf("scripts/install-tools.sh sets no %s", pin)
	}
	out, err := exec.CommandContext(t.Context(), path, versionFlag).CombinedOutput() //nolint:gosec // G204: a pinned tool from PATH with a fixed flag.
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", path, versionFlag, err, out)
	}
	if !slices.Contains(strings.Fields(string(out)), string(m[1])) {
		t.Fatalf("%s is %q, want the pinned %s", path, out, m[1])
	}
	return path
}

// startExternal starts the Node of an external suite, with the Route
// /up/h1/ on the http listener web and the https listener secure. The clients
// take no part in the harness's trust, and h2spec speaks TLS 1.2 at most,
// below the default tls.minVersion.
func startExternal(t testing.TB) *gateway {
	t.Helper()
	top := newTopology(t)
	o := startOrigin(t, top)
	return startNode(t, top, o, smallBundle(&smallListener{http3: servesHTTP3(), minVersion: "1.2"},
		smallUpstream{name: "h1", address: o.addr(upH1)}))
}

// runExternal runs the client of an external suite and returns what it wrote.
// Its exit code only says whether a case failed, which the report says too. The
// client sees a fixed environment, so that its report reads the same wherever
// the suite runs: h3spec colors it where GITHUB_ACTIONS is true.
func runExternal(t testing.TB, path string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), externalGuard)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // G204: a pinned tool from PATH with arguments built by the suite.
	cmd.Env = []string{"LC_ALL=C"}
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("%s %v did not end: %v\n%s", path, args, err, out)
	}
	return string(out)
}

// TestExternalEnvironment: the client of an external suite sees nothing of the
// environment that the suite runs in.
func TestExternalEnvironment(t *testing.T) {
	t.Logf("rule: %s", externalDoc)
	t.Setenv("GITHUB_ACTIONS", "true")
	env, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	if got := runExternal(t, env); got != "LC_ALL=C\n" {
		t.Errorf("the client has this environment, want LC_ALL=C alone:\n%s", got)
	}
}

// hostPort splits the address of the listener p reaches.
func (g *gateway) hostPort(t testing.TB, p proto) (host, port string) {
	t.Helper()
	host, port, err := net.SplitHostPort(g.addr(p))
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

// h2specExcluded names the h2spec cases that the listener of p does not
// pass, with the reason.
func h2specExcluded(p proto) map[string]string {
	const refused = "net/http answers a malformed request with 400 and ends the stream, which RFC 9113 section 8.1.1 allows"
	out := map[string]string{
		"http2/6.5.3 Sends multiple values of SETTINGS_INITIAL_WINDOW_SIZE":                                          "net/http takes a SETTINGS frame that names a setting twice for an attack and closes the connection",
		"http2/8.1.2.2 Sends a HEADERS frame that contains the connection-specific header field":                     refused,
		`http2/8.1.2.2 Sends a HEADERS frame that contains the TE header field with any value other than "trailers"`: refused,
	}
	if p == h2c {
		out["http2/3.5 Sends invalid connection preface"] = "the http listener speaks HTTP/1.1 too, so it answers what is no HTTP/2 preface over HTTP/1.1, with 400, and closes"
	}
	return out
}

// TestH2Spec runs h2spec's cases, strict ones included, against the HTTP/2 of
// both listeners: h2c by prior knowledge, and TLS with ALPN h2. Its request is
// answered with more than the 5 bytes of content that the case of a negative
// window needs, which h2spec skips otherwise.
func TestH2Spec(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", externalDoc)
	h2spec := externalTool(t, "h2spec", "H2SPEC_VERSION", "--version")
	g := startExternal(t)
	for _, p := range h2Protos() {
		t.Run(p.String(), func(t *testing.T) {
			host, port := g.hostPort(t, p)
			report := filepath.Join(t.TempDir(), "h2spec.xml")
			args := []string{"--strict", "--timeout", "5", "--path", upH1.path(bSized), "--host", host, "--port", port, "--junit-report", report}
			if p.isTLS() {
				args = append(args, "--tls", "--insecure")
			}
			out := runExternal(t, h2spec, args...)
			raw, err := os.ReadFile(report) //nolint:gosec // G304: the report in the test's directory.
			if err != nil {
				t.Fatalf("h2spec wrote no report: %v\n%s", err, out)
			}
			checkExternal(t, string(raw), parseJUnit(t, raw), h2specExcluded(p))
		})
	}
}

// parseJUnit returns the cases of an h2spec report, named "<section>
// <description>".
func parseJUnit(t testing.TB, raw []byte) []externalCase {
	t.Helper()
	type result struct {
		Text string `xml:",innerxml"`
	}
	var doc struct {
		Suites []struct {
			Cases []struct {
				Section string  `xml:"package,attr"`
				Name    string  `xml:"classname,attr"`
				Failure *result `xml:"failure"`
				Error   *result `xml:"error"`
				Skipped *result `xml:"skipped"`
			} `xml:"testcase"`
		} `xml:"testsuite"`
	}
	if err := xml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse the h2spec report: %v", err)
	}
	var out []externalCase
	for _, s := range doc.Suites {
		for _, c := range s.Cases {
			e := externalCase{name: c.Section + " " + c.Name, passed: true}
			for kind, r := range map[string]*result{"failed": c.Failure, "failed with an error": c.Error, "skipped": c.Skipped} {
				if r != nil {
					e.passed, e.detail = false, kind+": "+r.Text
				}
			}
			out = append(out, e)
		}
	}
	return out
}

// h3specExcluded names the h3spec cases that the listener does not pass, with
// the reason.
func h3specExcluded() map[string]string {
	const (
		push    = "quic-go, which never pushes, skips the frames of server push like those of unknown type"
		section = "quic-go answers a header section it cannot decode with a reset of the stream, not with the close of the connection"
		table   = "quic-go, which keeps no dynamic table, reads nothing from the client's QPACK streams"
		fourth  = "the listener allows the three unidirectional streams a client needs, so h3spec does not get to open another"
	)
	return map[string]string{
		"MUST send PROTOCOL_VIOLATION if CRYPTO in 0-RTT is received [TLS 8.3]": "0-RTT is off, so h3spec has no 0-RTT keys to send CRYPTO with",

		"MUST send H3_MISSING_SETTINGS if the first control frame is not SETTINGS [HTTP/3 6.2.1]":                                 push + "; h3spec sends MAX_PUSH_ID first",
		"MUST send H3_FRAME_UNEXPECTED if CANCEL_PUSH is received in a request stream [HTTP/3 7.2.3]":                             push,
		"MUST send H3_FRAME_UNEXPECTED if PUSH_PROMISE is received [HTTP/3 7.2.5]":                                                push,
		"MUST send H3_ID_ERROR if CANCEL_PUSH names a push ID not allowed [HTTP/3 7.2.3]":                                         push,
		"MUST send H3_ID_ERROR if MAX_PUSH_ID goes down [HTTP/3 7.2.7]":                                                           push,
		"MUST send H3_FRAME_ERROR if MAX_PUSH_ID has octets after its push ID [HTTP/3 7.1]":                                       push,
		"MUST send H3_ID_ERROR if GOAWAY goes up [HTTP/3 5.2]":                                                                    "quic-go, which never pushes, takes no push ID from a client's GOAWAY",
		"MUST NOT buffer an over-long frame on a control stream [HTTP/3 7.1]":                                                     "quic-go closes the connection without buffering the frame, but with H3_FRAME_ERROR, which h3spec does not take",
		"MUST send QPACK_DECOMPRESSION_FAILED if an invalid static table index exists in a field line representation [QPACK 3.1]": section,
		"MUST send QPACK_DECOMPRESSION_FAILED if a field line references a dynamic table entry that is not there [QPACK 2.2.3]":   section,
		"MUST send QPACK_DECOMPRESSION_FAILED if a field line is cut short [QPACK 2.2.3]":                                         section,
		"MUST send QPACK_DECOMPRESSION_FAILED if a Huffman string is badly padded [QPACK 4.1.2]":                                  section,
		"MUST send QPACK_ENCODER_STREAM_ERROR if a new dynamic table capacity value exceeds the limit [QPACK 4.3.1]":              table,
		"MUST send H3_CLOSED_CRITICAL_STREAM if an encoder stream is closed [QPACK 4.2]":                                          table,
		"MUST send H3_CLOSED_CRITICAL_STREAM if a decoder stream is closed [QPACK 4.2]":                                           table,
		"MUST send H3_CLOSED_CRITICAL_STREAM if an encoder stream ends inside an instruction [QPACK 4.2]":                         table,
		"MUST send QPACK_DECODER_STREAM_ERROR if Insert Count Increment is 0 [QPACK 4.4.3]":                                       table,

		"MUST send H3_STREAM_CREATION_ERROR if a second control stream is opened [HTTP/3 6.2.1]": fourth,
		"MUST send H3_STREAM_CREATION_ERROR if a client opens a push stream [HTTP/3 6.2.2]":      fourth,
		"MUST send H3_STREAM_CREATION_ERROR if a second encoder stream is opened [QPACK 4.2]":    fourth,
		"MUST send H3_STREAM_CREATION_ERROR if a second decoder stream is opened [QPACK 4.2]":    fourth,
	}
}

// TestH3Spec runs h3spec's cases, the errors of QUIC, its TLS handshake,
// HTTP/3 and QPACK, against an https listener with http3.
func TestH3Spec(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, http3Item())
	t.Logf("rule: %s", externalDoc)
	h3spec := externalTool(t, "h3spec", "H3SPEC_VERSION", "-v")
	g := startExternal(t)
	host, port := g.hostPort(t, h3)
	out := runExternal(t, h3spec, "-n", host, port)
	checkExternal(t, out, parseHspec(out), h3specExcluded())
}

// parseHspec returns the cases of an h3spec run, the lines that end in a
// mark: [v] for a case that passed, [x] for one that failed and [-] for one
// h3spec left out.
func parseHspec(out string) []externalCase {
	var cases []externalCase
	for _, m := range regexp.MustCompile(`(?m)^ +(\S.*) \[([vx-])\]$`).FindAllStringSubmatch(out, -1) {
		c := externalCase{name: m[1], passed: m[2] == "v", detail: "failed"}
		if m[2] == "-" {
			c.detail = "did not run"
		}
		cases = append(cases, c)
	}
	return cases
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
)

// Digests and Nodes of the fixtures.
var (
	fleetActive = "sha256:" + strings.Repeat("b", 64)
	fleetLKG    = "sha256:" + strings.Repeat("a", 64)

	connectedNode = `{"nodeId":"` + testNodeID + `","cluster":"prod-eu","environment":"prod","state":"connected","admission":"token",` +
		`"enrolledAt":"2026-06-01T08:00:00Z","certificateNotAfter":"2026-06-02T08:00:00Z","status":{"replica":"r1","connected":true,` +
		`"connectedAt":"2026-06-01T08:00:01Z","lastSeen":"2026-06-01T10:00:00.5Z","binaryVersion":"0.4.0","schemaLevels":{},"ready":true,` +
		`"draining":false,"activeDigest":"` + fleetActive + `","lkgDigest":"` + fleetLKG + `","revocationSeq":4,"delivery":"acked"}}`
	silentNode = `{"nodeId":"01ARYZ6S41TSV4RRFFQ69G5FAA","cluster":"prod-us","environment":"prod","state":"disconnected","admission":"token",` +
		`"enrolledAt":"2026-06-01T08:00:00Z","certificateNotAfter":"2026-06-02T08:00:00Z"}`
	freshNode = `{"nodeId":"01ARYZ6S41TSV4RRFFQ69G5FAB","cluster":"prod-us","environment":"prod","state":"connected","admission":"token",` +
		`"enrolledAt":"2026-06-01T08:00:00Z","certificateNotAfter":"2026-06-02T08:00:00Z","status":{"replica":"r1","connected":true,` +
		`"connectedAt":"2026-06-01T08:00:01Z","lastSeen":"2026-06-01T10:00:00Z","binaryVersion":"0.4\u001b[2J","schemaLevels":{},"ready":false,` +
		`"draining":false,"revocationSeq":0,"delivery":"none"}}`
)

// call runs ruralz node with args and the flags of c.
func call(t *testing.T, c *resttest.Control, args ...string) result {
	t.Helper()
	return execute(t.Context(), Options{}, runtime.GOOS, nil, append(append([]string{"node"}, args...), c.Args()...)...)
}

// want checks a result.
func (r result) want(t *testing.T, name string, code int, stdout, stderr string) {
	t.Helper()
	if r.code != code || r.stdout != stdout || r.stderr != stderr {
		t.Errorf("%s: exit %d, want %d\nstdout:\n%s\nwant:\n%s\nstderr:\n%s\nwant:\n%s", name, r.code, code, r.stdout, stdout, r.stderr, stderr)
	}
}

// indented returns a JSON document as --output json prints it.
func indented(t *testing.T, doc string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Indent(&b, []byte(doc), "", "  "); err != nil {
		t.Fatal(err)
	}
	return b.String() + "\n"
}

// TestList prints every page of the Nodes, "-" for what a Node did not
// report, and the Nodes as received with --output json.
func TestList(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{"GET /api/v1/nodes": func(w http.ResponseWriter, r *http.Request) {
		page := `{"nodes":[` + connectedNode + `,` + silentNode + `],"next":"n2"}`
		if r.URL.Query().Get("cursor") == "n2" {
			page = `{"nodes":[` + freshNode + `]}`
		}
		resttest.JSON(http.StatusOK, page)(w, r)
	}})
	call(t, c, "list").want(t, "text", command.ExitOK, `NODE                        CLUSTER  STATE         ACTIVE            LAST-KNOWN-GOOD   VERSION  LAST SEEN
01ARYZ6S41TSV4RRFFQ69G5FAV  prod-eu  connected     rev-bbbbbbbbbbbb  rev-aaaaaaaaaaaa  0.4.0    2026-06-01T10:00:00.500Z
01ARYZ6S41TSV4RRFFQ69G5FAA  prod-us  disconnected  -                 -                 -        -
01ARYZ6S41TSV4RRFFQ69G5FAB  prod-us  connected     -                 -                 0.4`+"�"+`[2J  2026-06-01T10:00:00.000Z
`, "")
	if got, want := c.Lines(), []string{"GET /api/v1/nodes?limit=1000", "GET /api/v1/nodes?cursor=n2&limit=1000"}; !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
	call(t, c, "list", "--output", "json").want(t, "json", command.ExitOK, indented(t, `{"nodes":[`+connectedNode+`,`+silentNode+`,`+freshNode+`]}`), "")
}

// TestListCluster asks for one Cluster, whose Nodes may be none.
func TestListCluster(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{"GET /api/v1/nodes": resttest.JSON(http.StatusOK, `{"nodes":[]}`)})
	call(t, c, "list", "--cluster", "prod-eu").want(t, "text", command.ExitOK, "NODE  CLUSTER  STATE  ACTIVE  LAST-KNOWN-GOOD  VERSION  LAST SEEN\n", "")
	call(t, c, "list", "--cluster", "prod-eu", "--output", "json").want(t, "json", command.ExitOK, "{\n  \"nodes\": []\n}\n", "")
	if got, want := c.Lines()[0], "GET /api/v1/nodes?cluster=prod-eu&limit=1000"; got != want {
		t.Errorf("request %q, want %q", got, want)
	}
}

// mintedToken is the answer of enrollment-tokens.create without its token.
const mintedToken = `"id":"01J9ZK3M7Q8R2T4V6X8Y0A1B2C","cluster":"prod-eu","expires":"2026-06-01T11:00:00Z","serverCaFingerprint":"sha256:ca","trustRootFingerprint":"sha256:root"` //nolint:gosec // G101: an answer without its token.

// TestToken prints the token alone, or writes it to a file that only its
// owner reads and prints it nowhere else.
func TestToken(t *testing.T) {
	const line = "Enrollment token 01J9ZK3M7Q8R2T4V6X8Y0A1B2C admits one Node into Cluster prod-eu until 2026-06-01T11:00:00.000Z"
	c := resttest.New(t, map[string]http.HandlerFunc{
		"POST /api/v1/enrollment-tokens": resttest.JSON(http.StatusCreated, `{`+mintedToken+`,"token":"rznode1.secret"}`),
	})
	call(t, c, "token", "--cluster", "prod-eu").want(t, "text", command.ExitOK, "rznode1.secret\n", line+"\n")
	call(t, c, "token", "--cluster", "prod-eu", "--output", "json").want(t, "json", command.ExitOK, `{
  "id": "01J9ZK3M7Q8R2T4V6X8Y0A1B2C",
  "cluster": "prod-eu",
  "token": "rznode1.secret",
  "expires": "2026-06-01T11:00:00Z",
  "serverCaFingerprint": "sha256:ca",
  "trustRootFingerprint": "sha256:root"
}
`, "")
	path := filepath.Join(t.TempDir(), "token")
	call(t, c, "token", "--cluster", "prod-eu", "--output-file", path).want(t, "file", command.ExitOK, "", line+", in "+path+"\n")
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file under t.TempDir.
	if err != nil || string(b) != "rznode1.secret\n" {
		t.Errorf("file %q, %v; want the token", b, err)
	}
	if fi, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v, %v; want 0600", fi.Mode(), err)
	}
	r := call(t, c, "token", "--cluster", "prod-eu", "--output-file", path, "--output", "json")
	if r.code != command.ExitOK || strings.Contains(r.stdout+r.stderr, "secret") || !strings.Contains(r.stdout, `"id": "01J9ZK3M7Q8R2T4V6X8Y0A1B2C"`) {
		t.Errorf("file and json: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	for _, req := range c.Requests() {
		if want := `{"cluster":"prod-eu"}`; req.Body != want {
			t.Errorf("%s with %s, want %s", req.Line, req.Body, want)
		}
	}
}

// TestTokenRefused exits 2 and shows no token when the command line names no
// Cluster, the API refuses, its answer holds none, or the file cannot be
// written.
func TestTokenRefused(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing", "token")
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
		args   []string
		want   string
	}{
		{"no Cluster", nil, nil, "--cluster is required: name the Cluster the Node joins\nRun 'ruralz node token --help' for usage.\n"},
		{
			"refused", resttest.Problem(http.StatusForbidden, "RZ-CP-007", "needs security-admin"),
			[]string{"--cluster", "prod-eu"},
			"RZ-CP-007: needs security-admin\n",
		},
		{"no token", resttest.JSON(http.StatusCreated, `{`+mintedToken+`}`), []string{"--cluster", "prod-eu"}, "POST /api/v1/enrollment-tokens: the answer holds no token\n"},
		{
			"unwritable", resttest.JSON(http.StatusCreated, `{`+mintedToken+`,"token":"rznode1.secret"}`),
			[]string{"--cluster", "prod-eu", "--output-file", missing},
			"nobody holds the Enrollment token 01J9ZK3M7Q8R2T4V6X8Y0A1B2C, which was not written: --output-file " + missing + ": parent directory does not exist\n",
		},
	} {
		answers := map[string]http.HandlerFunc{}
		if tc.answer != nil {
			answers["POST /api/v1/enrollment-tokens"] = tc.answer
		}
		call(t, resttest.New(t, answers), append([]string{"token"}, tc.args...)...).want(t, tc.name, command.ExitNoResult, "", "ruralz node token: "+tc.want)
	}
}

// TestRevoke revokes a Node by its node.id and prints since when it is.
func TestRevoke(t *testing.T) {
	answer := `{"nodeId":"` + testNodeID + `","cluster":"prod-eu","environment":"prod","state":"revoked","admission":"token",` +
		`"enrolledAt":"2026-06-01T08:00:00Z","certificateNotAfter":"2026-06-02T08:00:00Z","revokedAt":"2026-06-01T10:00:00Z"}`
	c := resttest.New(t, map[string]http.HandlerFunc{"POST /api/v1/nodes/{nodeId}/revoke": resttest.JSON(http.StatusOK, answer)})
	call(t, c, "revoke", testNodeID).want(t, "text", command.ExitOK, "node "+testNodeID+" of Cluster prod-eu is revoked since 2026-06-01T10:00:00.000Z\n", "")
	call(t, c, "revoke", testNodeID, "--output", "json").want(t, "json", command.ExitOK, indented(t, answer), "")
	line := "POST /api/v1/nodes/" + testNodeID + "/revoke"
	if got := c.Lines(); !slices.Equal(got, []string{line, line}) {
		t.Errorf("requests %q, want %q twice", got, line)
	}
	call(t, c, "revoke", "prod-eu-1").want(t, "no node.id", command.ExitNoResult, "",
		"ruralz node revoke: prod-eu-1 is no node.id, a ULID: ruralz node list prints them\nRun 'ruralz node revoke --help' for usage.\n")
	unknown := resttest.New(t, map[string]http.HandlerFunc{
		"POST /api/v1/nodes/{nodeId}/revoke": resttest.Problem(http.StatusNotFound, "RZ-CP-025", "not found: Node "+testNodeID),
	})
	call(t, unknown, "revoke", testNodeID).want(t, "unknown", command.ExitNoResult, "", "ruralz node revoke: RZ-CP-025: not found: Node "+testNodeID+"\n")
}

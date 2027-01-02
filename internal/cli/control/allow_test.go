// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// TestAllow sends every Cluster that was named, in the order given, for the one relay,
// whatever its ID holds, and prints what the relay may serve and what it could before; a
// refusal exits 2 with what the leader said.
func TestAllow(t *testing.T) {
	const relay = "01JRELAY00000000000000000A"
	for _, c := range []struct {
		name   string
		args   []string
		path   string
		sent   string
		status int
		body   string
		code   int
		out    string
		errOut string
	}{
		{
			name: "a Cluster more", args: []string{relay, "prod-eu", "lab"},
			path: "/api/v1/replicas/" + relay + "/allow", sent: `{"clusters":["prod-eu","lab"]}`,
			status: http.StatusOK, body: `{"serverId":"` + relay + `","clusters":["lab","prod-eu"],"before":["prod-eu"]}`,
			code: command.ExitOK, out: "relay " + relay + " may serve Clusters lab, prod-eu; before: Cluster prod-eu\n",
		},
		{
			name: "other Clusters", args: []string{relay, "prod-us"},
			path: "/api/v1/replicas/" + relay + "/allow", sent: `{"clusters":["prod-us"]}`,
			status: http.StatusOK, body: `{"serverId":"` + relay + `","clusters":["prod-us"],"before":["lab","prod-eu"]}`,
			code: command.ExitOK, out: "relay " + relay + " may serve Cluster prod-us; before: Clusters lab, prod-eu\n",
		},
		{
			name: "the same Clusters", args: []string{relay, "prod-eu"},
			path: "/api/v1/replicas/" + relay + "/allow", sent: `{"clusters":["prod-eu"]}`,
			status: http.StatusOK, body: `{"serverId":"` + relay + `","clusters":["prod-eu"],"before":["prod-eu"]}`,
			code: command.ExitOK, out: "relay " + relay + " may serve Cluster prod-eu, as before\n",
		},
		{
			name: "text from the server", args: []string{"a/b?c", "lab"},
			path: "/api/v1/replicas/a%2Fb%3Fc/allow", sent: `{"clusters":["lab"]}`,
			status: http.StatusOK, body: `{"serverId":"a\u001b[31m","clusters":["l\nab"],"before":["p\u0007"]}`,
			code: command.ExitOK, out: "relay a\uFFFD[31m may serve Cluster l\uFFFDab; before: Cluster p\uFFFD\n",
		},
		{
			name: "refused", args: []string{relay, "lab"},
			path: "/api/v1/replicas/" + relay + "/allow", sent: `{"clusters":["lab"]}`,
			status: http.StatusNotFound, body: `{"status":404,"code":"RZ-CP-025","detail":"not found: Cluster lab"}`,
			code: command.ExitNoResult, errOut: "RZ-CP-025: not found: Cluster lab",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent, err := io.ReadAll(r.Body)
				if r.Method != http.MethodPost || r.URL.EscapedPath() != c.path || r.Header.Get("Authorization") != "Bearer "+apiToken ||
					err != nil || string(sent) != c.sent {
					t.Errorf("%s %s with %s, %v; want POST %s with %s", r.Method, r.URL.EscapedPath(), sent, err, c.path, c.sent)
				}
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			}))
			t.Cleanup(srv.Close)
			file := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(file, []byte(apiToken), 0o600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"control", "allow", "--control", srv.URL, "--token-file", file}, c.args...)
			code, out, errOut := run(t, Options{}, nil, args...)
			if code != c.code || out != c.out || !strings.Contains(errOut, c.errOut) {
				t.Errorf("allow = %d\n%q\n%q\nwant %d\n%q\n%q", code, out, errOut, c.code, c.out, c.errOut)
			}
		})
	}
}

// TestAllowNamesWhatIsMissing: the command changes nothing without a relay and at least one
// Cluster, since an empty list would take a relay its last Nodes.
func TestAllowNamesWhatIsMissing(t *testing.T) {
	flags := stepUpAPI(t, "/none", http.StatusOK, "")
	for want, args := range map[string][]string{
		"missing arguments SERVER_ID and CLUSTER": {"control", "allow"},
		"missing argument CLUSTER":                {"control", "allow", "01JRELAY"},
	} {
		if code, out, errOut := run(t, Options{}, nil, append(args, flags...)...); code != command.ExitNoResult || out != "" || !strings.Contains(errOut, want) {
			t.Errorf("%q = %d, %q, %q; want 2 and %q", args, code, out, errOut, want)
		}
	}
}

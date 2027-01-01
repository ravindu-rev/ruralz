// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// stepUpAPI serves one operation that needs apiToken and the TOTP code
// 654321, answering it with status and body, and returns the flags that
// reach it. Any other request fails the test.
func stepUpAPI(t *testing.T, path string, status int, body string) []string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodPost || r.URL.Path != path || r.Header.Get("Authorization") != "Bearer "+apiToken:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
		case r.Header.Get("X-Ruralz-TOTP") != "654321":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"status":403,"code":"RZ-CP-007","detail":"step-up","stepUp":true}`))
		default:
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(srv.Close)
	tf := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tf, []byte(apiToken), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{"--control", srv.URL, "--token-file", tf}
}

// TestConfirm ends the restore hold with step-up and prints the hold with
// what the Nodes of each Cluster run; without a hold it changes nothing and
// exits 0; a refusal and a missing code exit 2.
func TestConfirm(t *testing.T) {
	const path = "/api/v1/control-store/confirm"
	a, b := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	totp := func(context.Context, string) (string, error) { return "654321\n", nil }
	for _, c := range []struct {
		name   string
		status int
		body   string
		prompt func(context.Context, string) (string, error)
		code   int
		out    string
		errOut string
	}{
		{
			name: "a restore's hold", status: http.StatusOK, prompt: totp,
			body: `{"confirmed":true,"hold":{"since":"2027-01-04T01:02:03.5+01:00","reason":"restore","clusters":[
				{"cluster":"edge","environment":"prod","adopted":"` + a + `","reported":[{"digest":"` + a + `","nodes":3,"recorded":true},{"digest":"` + b + `","nodes":1,"recorded":false}],"idle":1},
				{"cluster":"lab","reported":[],"idle":0},
				{"cluster":"prod-eu","environment":"prod","adopted":"` + a + `","reported":[{"digest":"` + a + `","nodes":12,"recorded":true}],"idle":0},
				{"cluster":"prod-us","environment":"prod","adopted":"` + b + `","reported":[{"digest":"` + b + `","nodes":2,"recorded":false}],"idle":0},
				{"cluster":"spare","reported":[],"idle":2}]}}`,
			code: command.ExitOK,
			out: "confirmed: the restore hold of 2027-01-04T00:02:03Z ended, deliveries resume\n" +
				"edge: 3 Nodes on " + a + ", adopted; 1 Node on " + b + ", a Revision Ruralz Control does not hold; 1 Node without a Revision\n" +
				"lab: no connected Node\n" +
				"prod-eu: 12 Nodes on " + a + ", adopted\n" +
				"prod-us: 2 Nodes on " + b + ", adopted, a Revision Ruralz Control does not hold\n" +
				"spare: 2 Nodes without a Revision\n",
		},
		{
			name: "a rebuild's hold without Clusters", status: http.StatusOK, prompt: totp,
			body: `{"confirmed":true,"hold":{"since":"2027-01-04T00:00:00Z","reason":"rebuild","clusters":[]}}`,
			code: command.ExitOK, out: "confirmed: the rebuild hold of 2027-01-04T00:00:00Z ended, deliveries resume\n",
		},
		{
			name: "no hold", status: http.StatusOK, prompt: totp, body: `{"confirmed":false}`,
			code: command.ExitOK, out: "no restore hold: nothing to confirm\n",
		},
		{
			name: "text from the server", status: http.StatusOK, prompt: totp,
			body: `{"confirmed":true,"hold":{"since":"2027-01-04T00:00:00Z","reason":"re\u001b[31mstore","clusters":[{"cluster":"a\nb","reported":[],"idle":0}]}}`,
			code: command.ExitOK, out: "confirmed: the re\uFFFD[31mstore hold of 2027-01-04T00:00:00Z ended, deliveries resume\na\uFFFDb: no connected Node\n",
		},
		{
			name: "refused", status: http.StatusServiceUnavailable, prompt: totp,
			body: `{"status":503,"code":"RZ-CP-010","detail":"no leader"}`,
			code: command.ExitNoResult, errOut: "RZ-CP-010: no leader",
		},
		{
			name: "no TOTP code", status: http.StatusOK, body: `{"confirmed":true}`,
			prompt: func(context.Context, string) (string, error) { return "", os.ErrClosed },
			code:   command.ExitNoResult, errOut: "needs step-up TOTP",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			flags := stepUpAPI(t, path, c.status, c.body)
			code, out, errOut := run(t, Options{Prompt: c.prompt}, nil, append([]string{"control", "confirm"}, flags...)...)
			if code != c.code || out != c.out || !strings.Contains(errOut, c.errOut) {
				t.Errorf("confirm = %d\n%q\n%q\nwant %d\n%q\n%q", code, out, errOut, c.code, c.out, c.errOut)
			}
		})
	}
}

// TestRESTFlags: every verb that calls the REST API takes --control and
// --token-file from the command line alone, and names the one missing.
func TestRESTFlags(t *testing.T) {
	flags := stepUpAPI(t, "/none", http.StatusOK, "")
	environ := []string{"RURALZ_ADMIN_URL=" + flags[1], "RURALZ_ADMIN_TOKEN_FILE=" + flags[3]}
	for _, args := range [][]string{
		{"control", "confirm"},
		{"control", "finalize"},
		{"control", "backup", "--output-file", filepath.Join(t.TempDir(), "backup")},
		{"control", "allow", "01JRELAY", "lab"},
	} {
		if code, _, errOut := run(t, Options{}, environ, append(args, flags[2:]...)...); code != command.ExitNoResult || !strings.Contains(errOut, "--control is required") {
			t.Errorf("%q without --control = %d, %q", args, code, errOut)
		}
		if code, _, errOut := run(t, Options{}, environ, append(args, flags[:2]...)...); code != command.ExitNoResult || !strings.Contains(errOut, "--token-file is required") {
			t.Errorf("%q without --token-file = %d, %q", args, code, errOut)
		}
	}
}

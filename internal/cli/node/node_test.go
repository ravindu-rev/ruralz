// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/completion"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// TestSpecsAreValid: the rows pass command.Check and name the node noun and
// its commands, with the summaries of the command table
// (docs/reference/01-cli-and-api-surface.md, "Command table"), and
// completion offers each.
func TestSpecsAreValid(t *testing.T) {
	specs := Specs(Options{})
	if err := command.Check(specs); err != nil {
		t.Fatalf("Check(Specs) = %v", err)
	}
	type row struct{ path, summary string }
	var got []row
	for _, s := range specs {
		got = append(got, row{s.Name(), s.Summary})
	}
	want := []row{
		{"node", "Operate Nodes"},
		{"node list", "Nodes with active and Last-Known-Good digests"},
		{"node drain", "Drain the local ruralzd"},
		{"node dump", "Save /config/dump, secrets omitted"},
		{"node token", "One-time Enrollment token"},
		{"node revoke", "Revoke an enrollment identity"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("Specs = %+v, want %+v", got, want)
	}
	var paths []string
	for _, e := range completion.Entries(specs) {
		paths = append(paths, strings.Join(e.Path, " "))
	}
	if want := []string{"node", "node drain", "node dump", "node list", "node revoke", "node token"}; !slices.Equal(paths, want) {
		t.Errorf("completion entries = %q, want %q", paths, want)
	}
}

// TestOptionsDefaults: the zero Options run on the real clock and host,
// and set ones replace them.
func TestOptionsDefaults(t *testing.T) {
	if (Options{}).timer() == nil || (Options{}).machine() == nil {
		t.Fatal("the zero Options have no clock or host")
	}
	clk := clocktest.New(epoch())
	if got := (Options{Clock: clk}).timer(); got != clk {
		t.Errorf("timer() = %v, want the configured clock", got)
	}
	h := newFakeHost(t.TempDir())
	if got := (Options{host: h}).machine(); got != h {
		t.Errorf("machine() = %v, want the configured host", got)
	}
}

// TestFlags: drain takes --data-dir, --timeout (5m, positive) and --output
// text or json; dump takes the admin flags, --output-file and --timeout
// (5m, 0 meaning none), and no --output, its output being the document;
// list, token and revoke take the flags of the REST API and --output, and
// beside them list and token --cluster and token --output-file.
func TestFlags(t *testing.T) {
	type flag struct{ name, def string }
	flags := func(s command.Spec) []flag {
		var out []flag
		for _, f := range command.FlagSpecsOf(s) {
			out = append(out, flag{f.Name, f.Default})
		}
		return out
	}
	drain := []flag{{"data-dir", ""}, {"output", "text"}, {"timeout", "5m"}}
	if got := flags(DrainSpec(Options{})); !slices.Equal(got, drain) {
		t.Errorf("drain flags = %v, want %v", got, drain)
	}
	dump := []flag{
		{"admin", ""},
		{"admin-token-file", ""},
		{"ca-file", ""},
		{"client-cert", ""},
		{"client-key", ""},
		{"output-file", ""},
		{"timeout", "5m"},
	}
	if got := flags(DumpSpec(Options{})); !slices.Equal(got, dump) {
		t.Errorf("dump flags = %v, want %v", got, dump)
	}
	list := []flag{{"ca-file", ""}, {"cluster", ""}, {"control", ""}, {"output", "text"}, {"token-file", ""}}
	if got := flags(ListSpec(Options{})); !slices.Equal(got, list) {
		t.Errorf("list flags = %v, want %v", got, list)
	}
	token := slices.Insert(slices.Clone(list), 4, flag{"output-file", ""})
	if got := flags(TokenSpec(Options{})); !slices.Equal(got, token) {
		t.Errorf("token flags = %v, want %v", got, token)
	}
	revoke := slices.Delete(slices.Clone(list), 1, 2)
	if got := flags(RevokeSpec(Options{})); !slices.Equal(got, revoke) {
		t.Errorf("revoke flags = %v, want %v", got, revoke)
	}
	for _, f := range command.FlagSpecsOf(DumpSpec(Options{})) {
		if f.Name == "timeout" && !f.ZeroNone {
			t.Error("dump --timeout does not take 0 for none")
		}
	}
	for _, f := range command.FlagSpecsOf(DrainSpec(Options{})) {
		switch f.Name {
		case "timeout":
			if f.ZeroNone {
				t.Error("drain --timeout takes 0")
			}
		case "output":
			if !slices.Equal(f.Values, []string{"text", "json"}) {
				t.Errorf("drain --output values = %v", f.Values)
			}
		case "data-dir":
			if f.Complete != command.CompleteDir {
				t.Errorf("drain --data-dir completes %v, want dir", f.Complete)
			}
		}
	}
}

// TestHelp: each command's help names its flags and explains what it
// does; drain's help prints on every platform.
func TestHelp(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"node", "drain", "--help"}, []string{
			"Usage: ruralz node drain [FLAGS]", "Drain the local ruralzd.", "SIGTERM",
			"--data-dir PATH", "(default $RURALZ_DATA_DIR, else /var/lib/ruralz)", "--timeout DURATION",
			"(default 5m)", "--output text|json",
		}},
		{[]string{"node", "dump", "--help"}, []string{
			"Usage: ruralz node dump [FLAGS]", "Save /config/dump, secrets omitted.", "ruralz bundle diff source",
			"--admin URL", "--admin-token-file PATH", "--ca-file PATH", "--client-cert PATH", "--client-key PATH",
			"--output-file PATH", "(default 5m; 0 means none)",
		}},
		{[]string{"node", "list", "--help"}, []string{
			"Usage: ruralz node list [FLAGS]", "Nodes with active and Last-Known-Good digests.", "quarantined",
			"--control URL", "--token-file PATH", "--cluster NAME", "--output text|json",
		}},
		{[]string{"node", "token", "--help"}, []string{
			"Usage: ruralz node token [FLAGS]", "One-time Enrollment token.", "RURALZ_ENROLLMENT_TOKEN_FILE",
			"--cluster NAME", "(required)", "--output-file PATH",
		}},
		{[]string{"node", "revoke", "--help"}, []string{
			"Usage: ruralz node revoke NODE_ID [FLAGS]", "Revoke an enrollment identity.", "enrolls again only with a new token",
		}},
	} {
		for _, goos := range []string{"linux", "darwin", "windows"} {
			r := execute(t.Context(), Options{}, goos, nil, tc.args...)
			if r.code != command.ExitOK || r.stderr != "" {
				t.Fatalf("%s %q = exit %d, stderr %q", goos, tc.args, r.code, r.stderr)
			}
			for _, w := range tc.want {
				if !strings.Contains(r.stdout, w) {
					t.Errorf("%s %q lacks %q:\n%s", goos, tc.args, w, r.stdout)
				}
			}
		}
	}
}

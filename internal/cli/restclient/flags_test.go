// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restclient

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
)

// usages returns the usage text of each flag of f.
func usages(f *command.Flags) map[string]string {
	out := map[string]string{}
	for _, s := range f.Specs() {
		out[s.Name] = s.Usage
	}
	return out
}

// TestBind names --control and --token-file as required for a command that
// always calls the API, and says what they serve for one that may not.
func TestBind(t *testing.T) {
	f := command.NewFlags("ruralz control finalize")
	new(Flags).Bind(f)
	if u := usages(f); len(u) != 3 || !strings.HasSuffix(u["control"], "(required)") || !strings.HasSuffix(u["token-file"], "(required)") || u["ca-file"] == "" {
		t.Errorf("Bind = %q", u)
	}
	f = command.NewFlags("ruralz test run")
	new(Flags).BindFor(f, Use{Control: "that --env is read from", Note: " (with --bundle)"})
	if u := usages(f); u["control"] != "The REST API base that --env is read from (with --bundle)" || u["token-file"] != "The API token of --control (with --bundle)" || !strings.HasSuffix(u["ca-file"], " (with --bundle)") {
		t.Errorf("BindFor = %q", u)
	}
	f = command.NewFlags("ruralz bundle diff")
	new(Flags).BindFor(f, Use{SharedCAFile: true})
	if _, ok := usages(f)["ca-file"]; ok {
		t.Error("BindFor with a shared --ca-file binds it again")
	}
}

// TestUnused refuses each REST API flag that serves nothing, even given
// empty.
func TestUnused(t *testing.T) {
	for _, tt := range []struct {
		name, args, want string
	}{
		{"none", "", ""},
		{"--control", "--control=https://control.example:8090", "--control serves --env"},
		{"--token-file", "--token-file=", "--token-file serves --env"},
		{"--ca-file", "--ca-file=ca.pem", "--ca-file serves --env"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, api := command.NewFlags("ruralz bundle build"), &Flags{}
			api.BindFor(f, Use{})
			if _, err := f.Parse(strings.Fields(tt.args)); err != nil {
				t.Fatal(err)
			}
			err := api.Unused("--env")
			if got := ""; err != nil {
				got = err.Error()
				if got != tt.want || command.Code(t.Context(), err) != command.ExitNoResult {
					t.Errorf("Unused = %q, want %q", got, tt.want)
				}
			} else if tt.want != "" {
				t.Errorf("Unused accepts %s", tt.args)
			}
		})
	}
	f, api := command.NewFlags("ruralz bundle diff"), &Flags{}
	api.BindFor(f, Use{SharedCAFile: true})
	if err := api.Unused("a Revision"); err != nil {
		t.Errorf("Unused without --ca-file of its own = %v", err)
	}
}

// TestAnswerTimeout ends a call whose answer does not begin in time, which
// may pass.
func TestAnswerTimeout(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{"GET /x": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }})
	if err := client(t, c, Options{AnswerTimeout: time.Millisecond}).Call(t.Context(), http.MethodGet, "/x", nil, nil); !Temporary(err) {
		t.Errorf("Call = %v", err)
	}
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package envflags

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// testPipeline is the offline pipeline every test reads Environments with.
var testPipeline = sync.OnceValues(func() (*pipeline.Pipeline, error) {
	c, err := cel.New()
	if err != nil {
		return nil, err
	}
	return pipeline.New(pipeline.Options{Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), CEL: c})
})

// parsed returns the flags of a command line, bound without an option.
func parsed(t *testing.T, args ...string) *Flags {
	t.Helper()
	f, e := command.NewFlags("ruralz bundle build"), &Flags{}
	e.Bind(f, Options{})
	if _, err := f.Parse(args); err != nil {
		t.Fatalf("Parse(%q) = %v", args, err)
	}
	return e
}

// TestBind names every flag a Bundle reader takes and what it serves.
func TestBind(t *testing.T) {
	for _, tt := range []struct {
		name string
		o    Options
		want map[string]string
	}{
		{"a command that calls the API for --env alone", Options{}, map[string]string{
			"env":          "Render with this Environment's overlay and variables, read from --environments, else from --control",
			"environments": "Local Environment resources",
			"control":      "The REST API base that --env is read from without --environments",
			"token-file":   "The API token of --control",
			"ca-file":      "Extra trust anchors for --control",
		}},
		{"with a note", Options{Note: " (with --bundle)"}, map[string]string{
			"env":          "Render with this Environment's overlay and variables, read from --environments, else from --control (with --bundle)",
			"environments": "Local Environment resources (with --bundle)",
			"control":      "The REST API base that --env is read from without --environments (with --bundle)",
			"token-file":   "The API token of --control (with --bundle)",
			"ca-file":      "Extra trust anchors for --control (with --bundle)",
		}},
		{"with another use of --control and a shared --ca-file", Options{Control: "that Revisions are read from", SharedCAFile: true}, map[string]string{
			"env":          "Render with this Environment's overlay and variables, read from --environments, else from --control",
			"environments": "Local Environment resources",
			"control":      "The REST API base that Revisions are read from",
			"token-file":   "The API token of --control",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := command.NewFlags("ruralz bundle build")
			new(Flags).Bind(f, tt.o)
			specs := f.Specs()
			for _, s := range specs {
				if s.Usage != tt.want[s.Name] {
					t.Errorf("--%s: %q, want %q", s.Name, s.Usage, tt.want[s.Name])
				}
			}
			if len(specs) != len(tt.want) {
				t.Errorf("%d flags, want %d", len(specs), len(tt.want))
			}
		})
	}
}

// TestCheck accepts what names an Environment and its source, and refuses
// the rest with exit 2.
func TestCheck(t *testing.T) {
	const control = "--control=https://control.example:8090"
	for _, tt := range []struct {
		name   string
		args   []string
		called bool
		want   string
	}{
		{"nothing", nil, false, ""},
		{"a file", []string{"--environments=envs.yaml"}, false, ""},
		{"an Environment of a file", []string{"--env=prod", "--environments=envs.yaml"}, false, ""},
		{"an Environment of Ruralz Control", []string{"--env=prod", control, "--token-file=t"}, false, ""},
		{"an empty Environment", []string{"--env="}, false, "--env needs an Environment name"},
		{"an empty file", []string{"--environments="}, false, "--environments needs a file"},
		{"an Environment of nothing", []string{"--env=prod"}, false, "--env needs --environments, or --control and --token-file to read the Environment from Ruralz Control"},
		{"--control without --env", []string{control}, false, "--control serves --env without --environments"},
		{"--control beside a file", []string{"--env=prod", "--environments=envs.yaml", control}, false, "--control serves --env without --environments"},
		{"--token-file beside a file", []string{"--env=prod", "--environments=envs.yaml", "--token-file=t"}, false, "--token-file serves --env without --environments"},
		{"--control the command calls anyway", []string{"--env=prod", "--environments=envs.yaml", control}, true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := parsed(t, tt.args...).Check(tt.called)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("Check(%q) = %v", tt.args, err)
			case tt.want != "" && (err == nil || err.Error() != tt.want || command.Code(t.Context(), err) != command.ExitNoResult):
				t.Errorf("Check(%q) = %v, want %q", tt.args, err, tt.want)
			}
		})
	}
}

// TestOne refuses a file of Environments without one to render.
func TestOne(t *testing.T) {
	if err := parsed(t, "--environments=envs.yaml").One("ruralz dev run"); err == nil || err.Error() != "--environments needs --env: ruralz dev run renders one Environment" {
		t.Errorf("One = %v", err)
	}
	for _, args := range [][]string{nil, {"--env=prod", "--environments=envs.yaml"}} {
		if err := parsed(t, args...).One("ruralz dev run"); err != nil {
			t.Errorf("One of %q = %v", args, err)
		}
	}
}

// environment is what environments.get answers for prod.
const environment = `{"name":"prod","spec":{"overlay":"live","promotion":{"from":"staging"},"variables":{"HOST":"orders.example"}},"clusters":[],"mixed":false}`

// TestLoadFromControl reads each Environment a command names once, as a
// file the pipeline renders with, whose promotion.from it need not hold.
func TestLoadFromControl(t *testing.T) {
	p, err := testPipeline()
	if err != nil {
		t.Fatal(err)
	}
	c := resttest.New(t, map[string]http.HandlerFunc{"GET /api/v1/environments/{name}": resttest.JSON(http.StatusOK, environment)})
	e := parsed(t, append(c.Args(), "--env=prod")...)
	for range 2 {
		if err := e.Load(t.Context(), p, restclient.Options{}, "prod", "", "prod"); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := c.Lines(), []string{"GET /api/v1/environments/prod"}; !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
	src := e.Source("prod")
	if src.Path != "api/v1/environments/prod.json" || src.FS == nil {
		t.Errorf("Source = %+v", src)
	}
	// Not a warning either: nobody wrote the file.
	envs, err := p.ReadEnvironments(t.Context(), src)
	if err != nil || len(envs.Diagnostics()) > 0 || !slices.Equal(envs.FileOrder(), []string{"prod"}) {
		t.Fatalf("ReadEnvironments = %v, %v, %v", envs.FileOrder(), envs.Diagnostics(), err)
	}
	if !e.Source("staging").IsZero() {
		t.Error("an Environment that was not read has a source")
	}

	dir := t.TempDir()
	for name, text := range map[string]string{
		"ruralz.yaml": "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata: {name: edge}\nspec:\n  listeners:\n    - {name: http, protocol: http, port: 8080}\n",
		"up.yaml":     "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: orders}\nspec:\n  endpoints: [{address: \"${HOST}:80\"}]\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, err := p.Run(t.Context(), pipeline.Request{Source: loader.Source{Path: dir}, Environments: src, Environment: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	// The overlay "live" is not there: the Environment's own spec rules.
	if ds := res.Diagnostics; !ds.HasErrors() || !strings.Contains(ds[0].Message, "live") {
		t.Errorf("Run = %v, want the missing overlay live", ds)
	}
}

// directoryConverter is an apiVersion that calls the overlay of an Environment
// its directory, and that has no promotion.
type directoryConverter struct{}

func (directoryConverter) APIVersion() string { return "ruralz/v9" }

func (directoryConverter) ToHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	return doc, nil
}

func (directoryConverter) FromHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	spec, _ := doc.Get("spec")
	for i := range spec.Members {
		switch m := &spec.Members[i]; m.Key {
		case "overlay":
			m.Key = "directory"
		case "promotion":
			return doc, diag.List{{Code: "RZ-CFG-007", Severity: diag.SeverityError, Path: diag.Path{diag.Field("spec"), diag.Field("promotion")}, Message: "this version has no promotion"}}
		}
	}
	return doc, nil
}

// TestFetchVersion writes an Environment of Ruralz Control, which answers in
// the form of the hub, in the newest apiVersion the build serves and in the
// fields of that version; one that does not convert exits 2.
func TestFetchVersion(t *testing.T) {
	newer, err := convert.NewRegistry(convert.Lifecycle{APIVersions: map[string]convert.Notice{convert.HubAPIVersion: {Removal: "9.9.0"}}}, convert.V1alpha1(), directoryConverter{})
	if err != nil {
		t.Fatal(err)
	}
	const answer = `{"name":"prod","spec":{"overlay":"live","variables":{"HOST":"orders.example"}}}`
	for _, tt := range []struct {
		name, answer  string
		conv          *convert.Registry
		version, spec string
		refused       string
	}{
		{"a build of milestone M2", answer, convert.DefaultFor(milestone.Serving{Release: 2}), "ruralz/v1alpha1", "overlay", ""},
		{"a build of milestone M3", answer, convert.DefaultFor(milestone.Serving{Release: 3}), "ruralz/v1beta1", "overlay", ""},
		{"a version with other fields", answer, newer, "ruralz/v9", "directory", ""},
		{
			"a version without a field", environment, newer, "", "",
			"GET /api/v1/environments/prod: the Environment does not convert to ruralz/v9: this version has no promotion (RZ-CFG-007)",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := resttest.New(t, map[string]http.HandlerFunc{"GET /api/v1/environments/{name}": resttest.JSON(http.StatusOK, tt.answer)})
			client, err := parsed(t, append(c.Args(), "--env=prod")...).Client(restclient.Options{})
			if err != nil {
				t.Fatal(err)
			}
			src, err := fetch(t.Context(), client, tt.conv, "prod")
			if tt.refused != "" {
				if err == nil || err.Error() != tt.refused || command.Code(t.Context(), err) != command.ExitNoResult || !src.IsZero() {
					t.Errorf("fetch = %+v, %v, want exit 2 with %q", src, err, tt.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			text, err := fs.ReadFile(src.FS, src.Path)
			want := "{\n  \"apiVersion\": \"" + tt.version + "\",\n  \"kind\": \"Environment\",\n  \"metadata\": {\n    \"name\": \"prod\"\n  },\n" +
				"  \"spec\": {\n    \"" + tt.spec + "\": \"live\",\n    \"variables\": {\n      \"HOST\": \"orders.example\"\n    }\n  }\n}\n"
			if err != nil || string(text) != want {
				t.Errorf("the file is\n%s%v, want\n%s", text, err, want)
			}
		})
	}
}

// TestLoadRefusals exits 2 for an Environment Ruralz Control does not
// answer.
func TestLoadRefusals(t *testing.T) {
	p, err := testPipeline()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		h    http.HandlerFunc
		want string
	}{
		{"unknown", resttest.Problem(http.StatusNotFound, "RZ-CP-025", "Environment prod is not found"), "RZ-CP-025: Environment prod is not found"},
		{"another Environment", resttest.JSON(http.StatusOK, `{"name":"dev","spec":{}}`), "the answer holds no Environment prod"},
		{"without a spec", resttest.JSON(http.StatusOK, `{"name":"prod"}`), "the answer holds no Environment prod"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := resttest.New(t, map[string]http.HandlerFunc{"GET /api/v1/environments/{name}": tt.h})
			e := parsed(t, append(c.Args(), "--env=prod")...)
			err := e.Load(t.Context(), p, restclient.Options{}, "prod")
			if err == nil || !strings.Contains(err.Error(), tt.want) || command.Code(t.Context(), err) != command.ExitNoResult {
				t.Errorf("Load = %v, want %q", err, tt.want)
			}
			if !e.Source("prod").IsZero() {
				t.Error("a refused Environment has a source")
			}
		})
	}
	if err := parsed(t, "--env=prod", "--control=https://control.example:8090").Load(t.Context(), p, restclient.Options{}, "prod"); err == nil || err.Error() != "--token-file is required" {
		t.Errorf("Load without a token = %v", err)
	}
}

// TestLoadFile reads the --environments file, whatever Environment a
// command names, and refuses one that cannot be read or declares none.
func TestLoadFile(t *testing.T) {
	p, err := testPipeline()
	if err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, text string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "envs.yaml")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const dev = "apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata: {name: dev}\nspec: {}\n"
	file := write(t, dev)
	e := parsed(t, "--environments", file)
	if err := e.Load(t.Context(), p, restclient.Options{}, ""); err != nil {
		t.Fatal(err)
	}
	if got := e.Source("any"); got.FS != nil || got.Path != file {
		t.Errorf("Source = %+v, want the file", got)
	}
	envs, err := e.ReadFile(t.Context(), p)
	if err != nil || !slices.Equal(envs.FileOrder(), []string{"dev"}) {
		t.Errorf("ReadFile = %v, %v", envs, err)
	}
	missing := filepath.Join(t.TempDir(), "none.yaml")
	empty := write(t, "# nothing\n")
	for _, tt := range []struct{ name, file, want string }{
		{"missing", missing, "cannot read --environments " + missing + ": "},
		{"no Environment", empty, "no Environment in " + empty},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := parsed(t, "--environments", tt.file).Load(t.Context(), p, restclient.Options{}, "")
			if err == nil || !strings.HasPrefix(err.Error(), tt.want) || command.Code(t.Context(), err) != command.ExitNoResult {
				t.Errorf("Load = %v, want %q", err, tt.want)
			}
		})
	}
	// A file whose one Environment fails its checks says why by its
	// findings.
	if err := parsed(t, "--environments", write(t, dev+"  bogus: 1\n")).Load(t.Context(), p, restclient.Options{}, ""); err != nil {
		t.Errorf("Load of an Environment with an error = %v", err)
	}
	if err := parsed(t).Load(t.Context(), p, restclient.Options{}, ""); err != nil {
		t.Errorf("Load without flags = %v", err)
	}
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package envflags is the Environment a Bundle reader of the ruralz CLI
// renders for (docs/reference/01-cli-and-api-surface.md "Global flags"):
// --env names it, and its overlay and variables come from the local
// resources of --environments or, without that file, from Ruralz Control,
// which --control, --token-file and --ca-file name. Bind the flags from
// Command.Flags, Check them after parsing, Load what they name before the
// first run, and hand Source to the configuration pipeline. A command reads
// an Environment once: what Ruralz Control holds may change meanwhile, and
// every run of one command sees the same.
package envflags

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/render"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Flags are --env, --environments and the REST API flags of one command.
type Flags struct {
	// Env is --env and File --environments, each empty without one.
	Env, File string
	// API names the Ruralz Control an Environment is read from without a
	// File.
	API restclient.Flags

	f       *command.Flags
	client  *restclient.Client
	fetched map[string]loader.Source
}

// Options word the flags of a command.
type Options struct {
	// Control completes the usage of --control, "The REST API base ...";
	// empty for a command that calls the API for --env alone.
	Control string
	// Note ends the usage of every flag, such as " (with --bundle)".
	Note string
	// SharedCAFile leaves --ca-file to other flags of the command, which
	// set API.CAFile.
	SharedCAFile bool
}

// Bind defines the flags on f.
func (e *Flags) Bind(f *command.Flags, o Options) {
	e.f = f
	f.String(&e.Env, "env", "NAME", "",
		"Render with this Environment's overlay and variables, read from --environments, else from --control"+o.Note, command.CompleteNone)
	f.String(&e.File, "environments", "FILE", "", "Local Environment resources"+o.Note, command.CompleteFile)
	control := o.Control
	if control == "" {
		control = "that --env is read from without --environments"
	}
	e.API.BindFor(f, restclient.Use{Control: control, Note: o.Note, SharedCAFile: o.SharedCAFile})
}

// Check refuses an empty value of a flag, --env with nothing that says what
// its Environment holds, and REST API flags that serve nothing: those of a
// command that reads no Environment from Ruralz Control and, called being
// false, does not call it for anything else.
func (e *Flags) Check(called bool) error {
	if err := e.CheckFile(); err != nil {
		return err
	}
	if err := e.CheckName("env", e.Env); err != nil {
		return err
	}
	if e.Env != "" {
		if err := e.Needs("--env"); err != nil {
			return err
		}
	}
	if !called && (e.Env == "" || e.File != "") {
		return e.API.Unused("--env without --environments")
	}
	return nil
}

// CheckFile refuses --environments given empty.
func (e *Flags) CheckFile() error {
	if e.f.IsSet("environments") && e.File == "" {
		return command.Usagef("--environments needs a file")
	}
	return nil
}

// CheckName refuses the flag name, which names an Environment, when its
// value is given empty.
func (e *Flags) CheckName(name, value string) error {
	if e.f.IsSet(name) && value == "" {
		return command.Usagef("--%s needs an Environment name", name)
	}
	return nil
}

// Needs refuses flag, such as "--from-env", which names an Environment,
// when neither --environments nor --control says what it holds.
func (e *Flags) Needs(flag string) error {
	if e.File == "" && e.API.URL == "" {
		return command.Usagef("%s needs --environments, or --control and --token-file to read the Environment from Ruralz Control", flag)
	}
	return nil
}

// One refuses --environments without --env for cmd, such as "ruralz dev
// run", which renders one Environment: only ruralz bundle validate and audit
// run once per Environment of the file.
func (e *Flags) One(cmd string) error {
	if e.File != "" && e.Env == "" {
		return command.Usagef("--environments needs --env: %s renders one Environment", cmd)
	}
	return nil
}

// Client returns the client of the Ruralz Control the flags name, the same
// for every call of the command: o is what the first one gives.
func (e *Flags) Client(o restclient.Options) (*restclient.Client, error) {
	if e.client == nil {
		c, err := e.API.Client(o)
		if err != nil {
			return nil, err
		}
		e.client = c
	}
	return e.client, nil
}

// Load reads what the runs of a command need: the --environments file,
// which must declare an Environment, or without one the Environments names
// from Ruralz Control. Without either it reads nothing. An empty name is
// none.
func (e *Flags) Load(ctx context.Context, p *pipeline.Pipeline, o restclient.Options, names ...string) error {
	if e.File != "" {
		_, err := e.ReadFile(ctx, p)
		return err
	}
	for _, name := range names {
		if _, ok := e.fetched[name]; ok || name == "" {
			continue
		}
		client, err := e.Client(o)
		if err != nil {
			return err
		}
		src, err := fetch(ctx, client, p.Converters(), name)
		if err != nil {
			return err
		}
		if e.fetched == nil {
			e.fetched = map[string]loader.Source{}
		}
		e.fetched[name] = src
	}
	return nil
}

// Source returns where the pipeline reads the Environment name: the
// --environments file, or what Load read from Ruralz Control; the zero
// Source for an Environment neither holds.
func (e *Flags) Source(name string) loader.Source {
	if e.File != "" {
		return loader.Source{Path: e.File}
	}
	return e.fetched[name]
}

// ReadFile reads the --environments file and refuses one that cannot be
// read, or that declares no Environment: none passed its checks and the
// file holds no error, which would explain the loss.
func (e *Flags) ReadFile(ctx context.Context, p *pipeline.Pipeline) (*loader.Environments, error) {
	envs, err := p.ReadEnvironments(ctx, loader.Source{Path: e.File})
	if errors.Is(err, loader.ErrSource) {
		return nil, command.NoResultf("cannot read --environments %s: %s", e.File, strings.TrimPrefix(err.Error(), loader.ErrSource.Error()+": "))
	}
	if err != nil {
		return nil, err
	}
	if len(envs.FileOrder()) == 0 && !envs.Diagnostics().HasErrors() {
		return nil, command.NoResultf("no Environment in %s", e.File)
	}
	return envs, nil
}

// environmentsPath is the REST API's collection of Environments.
const environmentsPath = "/api/v1/environments/"

// fetch returns the Environment name of Ruralz Control as an environments
// file that holds it alone, in the newest apiVersion that conv serves: no run
// warns of a version that the user did not write. Diagnostics name the file
// by the path of the resource it came from.
func fetch(ctx context.Context, c *restclient.Client, conv *convert.Registry, name string) (loader.Source, error) {
	path := environmentsPath + url.PathEscape(name)
	var answer struct {
		Name string          `json:"name"`
		Spec json.RawMessage `json:"spec"`
	}
	if err := c.Call(ctx, http.MethodGet, path, nil, &answer); err != nil {
		return loader.Source{}, err
	}
	if answer.Name != name || len(answer.Spec) == 0 {
		return loader.Source{}, command.NoResultf("GET %s: the answer holds no Environment %s", path, name)
	}
	// The REST API answers in the form of the hub.
	doc, err := json.Marshal(struct {
		APIVersion string            `json:"apiVersion"`
		Kind       v1alpha1.Kind     `json:"kind"`
		Metadata   map[string]string `json:"metadata"`
		Spec       json.RawMessage   `json:"spec"`
	}{convert.HubAPIVersion, v1alpha1.KindEnvironment, map[string]string{"name": name}, answer.Spec})
	if err != nil {
		return loader.Source{}, err
	}
	newest := conv.Newest()
	doc, found, err := render.ConvertObject(ctx, doc, newest, conv)
	if err != nil {
		return loader.Source{}, err
	}
	if doc == nil {
		d, _ := found.FirstError()
		return loader.Source{}, command.NoResultf("GET %s: the Environment does not convert to %s: %s (%s)", path, newest, d.Message, d.Code)
	}
	var text bytes.Buffer
	if err := json.Indent(&text, doc, "", "  "); err != nil {
		return loader.Source{}, err
	}
	text.WriteByte('\n')
	file := strings.TrimPrefix(path, "/") + ".json"
	tree, err := sourcetree.New([]sourcetree.File{{Path: file, Data: text.Bytes()}})
	if err != nil {
		return loader.Source{}, command.NoResultf("GET %s: %w", path, err)
	}
	return loader.Source{FS: tree, Path: file}, nil
}

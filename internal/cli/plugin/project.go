// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/plugin/csharp"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/configschema"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ProjectFormat marks a Plugin project's file.
const ProjectFormat = "ruralz.plugin-project.v1"

// ProjectFile is the project file's name in a project directory.
const ProjectFile = "plugin.yaml"

// The PDK languages a project is written in.
const (
	LanguageGo         = "go"
	LanguageRust       = "rust"
	LanguageTypeScript = "typescript"
	LanguageCSharp     = "csharp"
)

// language is a PDK language, with the item that delivers it: the zero Item
// for one that every build serves. A notice is what the commands say of a
// language whose PDK is experimental.
type language struct {
	name    string
	planned milestone.Item
	notice  string
}

// languages returns the PDK languages, in the order messages list them.
func languages() []language {
	return []language{
		{name: LanguageRust},
		{name: LanguageGo},
		{name: LanguageTypeScript, planned: milestone.Item{Milestone: 3}},
		{name: LanguageCSharp, planned: milestone.Item{Milestone: 4, Track: milestone.TrafficPlugins}, notice: csharp.Notice},
	}
}

// serves reports whether the commands take the PDK language name, or the
// item that delivers it when a later release does.
func (o Options) serves(name string) (ok bool, planned milestone.Item) {
	for _, l := range languages() {
		if l.name != name {
			continue
		}
		if o.servesItem(l.planned) {
			return true, milestone.Item{}
		}
		return false, l.planned
	}
	return false, milestone.Item{}
}

// served lists the PDK languages the commands take: "rust or go".
func (o Options) served() string {
	var names []string
	for _, l := range languages() {
		if o.servesItem(l.planned) {
			names = append(names, l.name)
		}
	}
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " or " + names[last]
}

// noteExperiment says on the standard error that the PDK of a language is
// experimental, where it is.
func noteExperiment(sio command.IO, name string) {
	for _, l := range languages() {
		if l.name == name && l.notice != "" {
			_, _ = fmt.Fprintf(sio.Stderr, "ruralz plugin: %s\n", l.notice)
		}
	}
}

// Project is a Plugin project: its directory, name, language and the
// Plugin spec it builds, all but the image.
type Project struct {
	Dir      string
	Name     string
	Language string
	// Module is the path in Dir of a filter that is built already, which a project of the
	// proxy-wasm ABI may have in place of a Language.
	Module string
	Spec   v1alpha1.PluginSpec
}

// ModulePath is where build writes the project's module:
// build/<name>.wasm under its directory.
func (p *Project) ModulePath() string { return p.outputPath(p.Name + ".wasm") }

// nameRE is an RFC 1123 label, the form a Plugin's metadata.name and the
// project's module and crate names share.
func nameRE() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`) }

// problems collects a file's problems, each "<file>:<line>:<column>:
// <message>".
type problems []string

func (p *problems) add(file string, pos tree.Pos, format string, args ...any) {
	*p = append(*p, fmt.Sprintf("%s:%d:%d: %s", file, pos.Line, pos.Column, fmt.Sprintf(format, args...)))
}

// report prints the problems and exits 2, or returns nil without any.
func (p problems) report(sio command.IO) error {
	if len(p) == 0 {
		return nil
	}
	for _, line := range p {
		_, _ = fmt.Fprintln(sio.Stderr, line)
	}
	return command.Exit(command.ExitNoResult)
}

// loadProject reads dir's plugin.yaml. Every problem prints as
// "<file>:<line>:<column>: <message>" and exits 2.
func (o Options) loadProject(ctx context.Context, sio command.IO, dir string) (*Project, error) {
	path := filepath.Join(dir, ProjectFile)
	data, err := os.ReadFile(path) //nolint:gosec // G304: the project file of the directory the user names.
	if err != nil {
		return nil, command.NoResultf("cannot read the Plugin project %s: %w", path, err)
	}
	docs, ds, err := profile.Parse(ctx, data, 0, path, profile.FormatYAML, profile.Options{})
	if err != nil {
		return nil, err
	}
	var probs problems
	for _, d := range ds {
		probs = append(probs, fmt.Sprintf("%s:%d:%d: %s", path, d.Line, d.Column, d.Message))
	}
	if len(ds) > 0 {
		return nil, probs.report(sio)
	}
	if len(docs) != 1 || docs[0].Root == nil || docs[0].Root.Kind != tree.KindMap {
		probs.add(path, tree.Pos{Line: 1, Column: 1}, "a Plugin project file holds one object")
		return nil, probs.report(sio)
	}
	p := &Project{Dir: dir}
	d := projectDecoder{opts: o, file: path, probs: &probs}
	root := docs[0].Root
	spec := map[string]any{}
	for _, m := range root.Members {
		switch m.Key {
		case "format":
			if m.Value.Kind != tree.KindString || m.Value.Text != ProjectFormat {
				d.fail(m.Value.Pos, "format must be %s", ProjectFormat)
			}
		case "name":
			if p.Name = d.str(m); p.Name != "" && !nameRE().MatchString(p.Name) {
				d.fail(m.Value.Pos, "name %q is no RFC 1123 label: lower-case letters, digits and hyphens, at most 63", p.Name)
			}
		case "language":
			p.Language = d.language(m)
		case "module":
			p.Module = d.module(m)
		case "abi":
			p.Spec.ABI = d.abi(m)
		case "rootId":
			p.Spec.RootID = d.rootID(m)
		case "phases":
			p.Spec.Phases = d.phases(m.Value)
		case "capabilities":
			p.Spec.Capabilities = d.capabilities(m.Value)
		case "configSchema":
			if m.Value.Kind != tree.KindMap {
				d.fail(m.Value.Pos, "configSchema must be an object")
				continue
			}
			schema, _ := m.Value.JSONValue().(map[string]any)
			d.configSchema(m.Value, schema)
			p.Spec.ConfigSchema = schema
		case "limits":
			spec["limits"] = m.Value
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
	for _, name := range []string{"format", "name", "abi", "phases"} {
		if _, ok := root.Get(name); !ok {
			d.fail(root.Pos, "%s is required", name)
		}
	}
	d.checkABI(root, p)
	if n, ok := spec["limits"].(*tree.Node); ok {
		p.Spec.Limits = d.limits(n)
	}
	if err := probs.report(sio); err != nil {
		return nil, err
	}
	return p, nil
}

// projectDecoder decodes one project file, adding its problems.
type projectDecoder struct {
	opts  Options
	file  string
	probs *problems
}

func (d projectDecoder) fail(pos tree.Pos, format string, args ...any) {
	d.probs.add(d.file, pos, format, args...)
}

// str returns m's non-empty string value.
func (d projectDecoder) str(m tree.Member) string {
	if m.Value.Kind != tree.KindString || m.Value.Text == "" {
		d.fail(m.Value.Pos, "%s must be a non-empty string", m.Key)
		return ""
	}
	return m.Value.Text
}

// language returns m's PDK language, one the commands take; a language of a
// later release names its milestone.
func (d projectDecoder) language(m tree.Member) string {
	v := d.str(m)
	if v == "" {
		return ""
	}
	ok, planned := d.opts.serves(v)
	switch {
	case ok:
		return v
	case !planned.IsZero():
		d.fail(m.Value.Pos, "language %s is %s", v, planned.Tag())
	default:
		d.fail(m.Value.Pos, "language must be %s", d.opts.served())
	}
	return ""
}

// phases returns n's Phases: a non-empty list of distinct Phase names.
func (d projectDecoder) phases(n *tree.Node) []v1alpha1.Phase {
	if n.Kind != tree.KindList || len(n.Items) == 0 {
		d.fail(n.Pos, "phases must be a list of at least one Phase")
		return nil
	}
	var out []v1alpha1.Phase
	for _, it := range n.Items {
		p := v1alpha1.Phase(it.Text)
		if _, ok := phase.Parse(p); it.Kind != tree.KindString || !ok {
			d.fail(it.Pos, "%q is no Phase", it.Text)
			continue
		}
		if slices.Contains(out, p) {
			d.fail(it.Pos, "Phase %s is listed twice", p)
			continue
		}
		out = append(out, p)
	}
	return out
}

// capabilities returns n's Capabilities: a list of distinct Capabilities
// of Plugin ABI v1.
func (d projectDecoder) capabilities(n *tree.Node) []v1alpha1.Capability {
	if n.Kind != tree.KindList {
		d.fail(n.Pos, "capabilities must be a list")
		return nil
	}
	known := pluginhost.Capabilities()
	var out []v1alpha1.Capability
	for _, it := range n.Items {
		c := v1alpha1.Capability(it.Text)
		if it.Kind != tree.KindString || !slices.Contains(known, c) {
			d.fail(it.Pos, "%q is no Capability", it.Text)
			continue
		}
		if slices.Contains(out, c) {
			d.fail(it.Pos, "Capability %s is listed twice", c)
			continue
		}
		out = append(out, c)
	}
	return out
}

// configSchema checks schema as stage H checks a Plugin's: the configSchema
// vocabulary and its placement (configschema.Read), then the JSON Schema
// compile, its marked fields waived.
func (d projectDecoder) configSchema(n *tree.Node, schema map[string]any) {
	layout, err := configschema.Read(schema)
	if err != nil {
		d.fail(n.Pos, "configSchema: %v", err)
		return
	}
	if _, issues := checks.ConfigSchemas().Compile(configschema.Waive(schema, layout.Fields)); len(issues) > 0 {
		for _, is := range issues {
			d.fail(n.Pos, "configSchema%s: %s", pointerSuffix(is.Pointer), is.Message)
		}
	}
}

// pointerSuffix names a JSON Pointer after "configSchema".
func pointerSuffix(p string) string {
	if p == "" {
		return ""
	}
	return " at " + p
}

// limits returns n's limits: memoryBytes and timeout, in the forms
// Plugin.spec.limits takes.
func (d projectDecoder) limits(n *tree.Node) *v1alpha1.PluginLimits {
	if n.Kind != tree.KindMap {
		d.fail(n.Pos, "limits must be an object")
		return nil
	}
	for _, m := range n.Members {
		if m.Key != "memoryBytes" && m.Key != "timeout" {
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
	raw, err := json.Marshal(n.JSONValue())
	if err != nil {
		d.fail(n.Pos, "limits: %v", err)
		return nil
	}
	var l v1alpha1.PluginLimits
	if err := json.Unmarshal(raw, &l); err != nil {
		d.fail(n.Pos, "limits: %v", err)
		return nil
	}
	if l.MemoryBytes != nil && *l.MemoryBytes <= 0 || l.Timeout != nil && *l.Timeout <= 0 {
		d.fail(n.Pos, "limits.memoryBytes and limits.timeout must be positive")
		return nil
	}
	return &l
}

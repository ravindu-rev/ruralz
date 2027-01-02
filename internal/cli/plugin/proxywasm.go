// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/configschema"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// A project with abi proxy-wasm is a filter of that ABI
// (docs/reference/01-cli-and-api-surface.md "Filters of the proxy-wasm ABI"). It is
// written in Rust or Go with an SDK of the ABI, and builds with the toolchain that the
// SDK is for, or its plugin.yaml names in module, in place of language, the file that
// another toolchain has built. Its module states less than that of a guest of Plugin ABI
// v1, since SDKs export every callback and import functions that the filter never calls.
// A rootId picks the root context of a module that has several: the cases of the project
// run with it, and the artifact records it for the Plugin that names it.

// filterRustTarget is the wasm32 target that build compiles filters in Rust for, that of
// the examples of the SDK: the standard library of Rust has the time and random numbers
// there, and a panic says why in the guest log.
const filterRustTarget = "wasm32-wasip1"

// filterABI returns the item that delivers Plugins of the proxy-wasm ABI, the track whose
// exit has the configuration take them too.
func filterABI() milestone.Item {
	return milestone.Item{Milestone: 4, Track: milestone.TrafficPlugins}
}

// abi returns m's Plugin ABI, one that the commands take; that of a later release names
// its milestone.
func (d projectDecoder) abi(m tree.Member) v1alpha1.PluginABI {
	v := v1alpha1.PluginABI(d.str(m))
	served := d.opts.servesItem(filterABI())
	switch {
	case v == "", v == v1alpha1.PluginABIV1, v == v1alpha1.PluginABIProxyWasm && served:
		return v
	case v == v1alpha1.PluginABIProxyWasm:
		d.fail(m.Value.Pos, "abi %s is %s", v, filterABI().Tag())
	case served:
		d.fail(m.Value.Pos, "abi must be %s or %s", v1alpha1.PluginABIV1, v1alpha1.PluginABIProxyWasm)
	default:
		d.fail(m.Value.Pos, "abi must be %s", v1alpha1.PluginABIV1)
	}
	return ""
}

// rootID returns m's root ID, a text that spec.rootId of a Plugin takes.
func (d projectDecoder) rootID(m tree.Member) string {
	v := d.str(m)
	if v == "" {
		return ""
	}
	if err := proxywasm.CheckRootID(v); err != nil {
		d.fail(m.Value.Pos, "rootId %q: %v", v, err)
		return ""
	}
	return v
}

// module returns m's path of a filter that is built already, a file inside the project.
func (d projectDecoder) module(m tree.Member) string {
	v := d.str(m)
	if v != "" && !filepath.IsLocal(filepath.FromSlash(v)) {
		d.fail(m.Value.Pos, "module %q is no path inside the project", v)
		return ""
	}
	return v
}

// checkABI checks what the project p of root may hold under its abi: module in place of
// language, the languages that an SDK of the proxy-wasm ABI builds with, a rootId, and
// the keywords of the configSchema, as stage H checks them.
func (d projectDecoder) checkABI(root *tree.Node, p *Project) {
	filter := p.Spec.ABI == v1alpha1.PluginABIProxyWasm
	module, hasModule := root.Get("module")
	language, hasLanguage := root.Get("language")
	switch {
	case !hasLanguage && !hasModule && filter:
		d.fail(root.Pos, "language is required, or module for a filter that is built already")
	case !hasLanguage && !hasModule:
		d.fail(root.Pos, "language is required")
	case p.Spec.ABI == "": // The project has none that the commands take.
		return
	case hasModule && !filter:
		d.fail(module.Pos, "module is for a project of abi %s", v1alpha1.PluginABIProxyWasm)
	case hasModule && hasLanguage:
		d.fail(module.Pos, "module names a filter that is built already, in place of language")
	case filter && p.Language != "" && p.Language != LanguageRust && p.Language != LanguageGo:
		d.fail(language.Pos, "a filter of abi %s is written in %s or %s, and another toolchain's is named by module",
			v1alpha1.PluginABIProxyWasm, LanguageRust, LanguageGo)
	}
	if n, ok := root.Get("rootId"); ok && !filter && p.Spec.ABI != "" {
		d.fail(n.Pos, "rootId is for a project of abi %s", v1alpha1.PluginABIProxyWasm)
	}
	if n, ok := root.Get("configSchema"); ok {
		if layout, err := configschema.Read(p.Spec.ConfigSchema); err == nil {
			if err := layout.Fits(p.Spec.ABI); err != nil {
				d.fail(n.Pos, "configSchema: %v", err)
			}
		}
	}
}

// readModule returns the module of a project whose filter is built already, the file that
// module names, which no symbolic link leads out of the project. One past the limit of a
// Plugin artifact comes as so much more that the check refuses it.
func readModule(p *Project) ([]byte, error) {
	f, err := os.OpenInRoot(p.Dir, filepath.FromSlash(p.Module))
	if err != nil {
		return nil, command.NoResultf("cannot read the module of %s: %w", p.Name, err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, hub.MaxPluginBytes+1))
	if err != nil {
		return nil, command.NoResultf("cannot read the module of %s: %w", p.Name, err)
	}
	return b, nil
}

// buildGoFilter compiles the filter p, a WASI reactor, with the go on PATH, the toolchain
// that the Go SDK of the ABI is for. Neither the directory nor the commit of the project
// gets into the module, so the same sources have the same digest wherever they are built.
func buildGoFilter(ctx context.Context, sio command.IO, p *Project) ([]byte, error) {
	compiler, err := exec.LookPath("go")
	if err != nil {
		return nil, command.NoResultf("go is not on PATH: a filter in Go builds with the Go toolchain")
	}
	return buildGo(ctx, sio, p, []string{"GOOS=wasip1", "GOARCH=wasm"}, compiler, "build", "-buildmode=c-shared", "-trimpath", "-buildvcs=false")
}

// warnUnserved says on the standard error which functions the filter imports that a Node
// does not serve.
func warnUnserved(sio command.IO, info pluginhost.ModuleInfo) {
	if len(info.Unserved) > 0 {
		_, _ = fmt.Fprintf(sio.Stderr, "ruralz plugin: warning: %s\n", pluginhost.UnservedWarning(info.Unserved))
	}
}

// filterHelp is what the help of a command says of filters of the proxy-wasm ABI in a
// build that serves them, text, and else nothing.
func (o Options) filterHelp(text string) string {
	if !o.servesItem(filterABI()) {
		return ""
	}
	return "\n\n" + text
}

// What the help of build, push and inspect says of filters.
const (
	buildFilterHelp = `With abi proxy-wasm the project is a filter of that ABI, written with an SDK of
it, in Rust, which the cargo on PATH builds for wasm32-wasip1, or in Go, which
the go on PATH builds. When another toolchain has built it, module names it in
place of language. In a module with several root contexts, rootId picks the
one that ruralz plugin test runs. Prints the version of the ABI, the Phases
that the filter has a callback for and the Capabilities that its imports could
use, and warns of the functions it imports that a Node does not serve.`
	pushFilterHelp = `For a filter of the proxy-wasm ABI the ArtifactConfig has the rootId of the
project too, and a line on standard error names it, since the Plugin that
names the artifact in a Bundle needs the same rootId.`
	inspectFilterHelp = `For a filter of the proxy-wasm ABI these are the version of the ABI, the root ID
of its project, the Phases that it has a callback for, the Capabilities that
its imports could use and the functions it imports that a Node does not serve.`
)

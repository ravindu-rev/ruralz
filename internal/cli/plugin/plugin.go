// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package plugin is the plugin noun of the ruralz CLI
// (docs/reference/01-cli-and-api-surface.md "Plugin, AI and development
// verbs"; docs/architecture/05-wasm-plugin-system.md "Plugin commands"):
// ruralz plugin init, build, test, push and inspect.
//
// # Projects
//
// A Plugin project is a directory with plugin.yaml, format
// ruralz.plugin-project.v1: the Plugin's name, its PDK language, go, rust,
// typescript or csharp, and its spec without the image (abi, phases,
// capabilities, configSchema, limits, and the rootId of a filter). init writes
// one from the language's scaffold, pinning the PDK version this CLI ships
// with. build compiles it, with the tinygo on PATH for Go (wasip1, c-shared),
// the cargo on PATH for Rust (wasm32-unknown-unknown), the node on PATH for
// TypeScript (package typescript) or the dotnet on PATH for C# (package
// csharp), into build/<name>.wasm, then checks the module as a Node's activation does
// (pluginhost.CheckModule) and prints the Phases it exports and the
// Capabilities its imports request (pluginhost.Inspect). test builds
// and runs the project's tests/*.yaml cases on the in-process harness
// (cases.go). push builds, signs and publishes the module (push.go);
// inspect reads a published one (inspect.go).
//
// The commands take the languages and the ABIs this build serves
// (Options.Serves): another one is Planned. A project of the proxy-wasm ABI is a
// filter (proxywasm.go).
package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/plugin/csharp"
	"github.com/ravindu-rev/ruralz/internal/cli/plugin/typescript"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The PDK versions init pins, the ones this CLI ships with: the Go PDK's
// tag sdk/go/<GoPDKVersion>, the ruralz-pdk crate's version and that of the
// npm package @ruralz/pdk, held equal to sdk/go/pdk.Version,
// sdk/rust/Cargo.toml and sdk/typescript/package.json by the package's
// tests. Package csharp holds those of the C# PDK.
const (
	GoPDKVersion         = "v1.0.0"
	RustPDKVersion       = "1.0.0"
	TypeScriptPDKVersion = "1.0.0"
	// goPDKSum and goPDKModSum are the checksums that go.sum lists for the
	// Go PDK at GoPDKVersion and for its go.mod, held to sdk/go by the
	// package's tests: a Go scaffold builds at once, and with no other
	// module than the one this CLI shipped with.
	goPDKSum    = "h1:V9KqusybKzW9aCtwWZ3CeKoCvg3+/TInHD0JLpZOTds="
	goPDKModSum = "h1:ottN2RNgT27vQZEthOCqFxbPvtd0yjfRKG+GobgI5xo="
	// rustToolchain is the Rust release the PDK builds with, which a Rust
	// scaffold pins.
	rustToolchain = "1.100.1"
	// rustTarget is the wasm32 target build compiles Rust projects for.
	rustTarget = "wasm32-unknown-unknown"
	// esbuildVersion and typescriptVersion are the releases the PDK is
	// tested with, which a TypeScript scaffold pins.
	esbuildVersion    = "0.28.2"
	typescriptVersion = "7.1.2"
)

// scaffolds holds init's templates, by language, each file name ending in
// .tmpl, so no Go tooling reads them; gitignore.tmpl becomes .gitignore.
//
//go:embed scaffold
var scaffolds embed.FS

// Options are the dependencies of the plugin commands. The zero value is
// the real machine.
type Options struct {
	// Clock runs the Plugin limits, State Store timeouts and latency of
	// ruralz plugin test, and is the time of a test case that sets none and
	// of the signing configuration's service selection; nil is
	// clock.Real().
	Clock clock.Clock
	// Serves reports whether the commands take the PDK language that an item
	// delivers; nil is milestone.Current().Serves.
	Serves func(milestone.Item) bool
	// Compile replaces the toolchain run of build, test and push, building
	// p's module; nil runs tinygo, cargo, go, node or dotnet. Tests set it.
	Compile func(ctx context.Context, sio command.IO, p *Project) ([]byte, error)
	// Registry is the base of every registry connection, its root CAs and
	// transport; the credentials and user agent come from the command.
	Registry signing.RegistryOptions
	// HTTP calls the Sigstore services and GitHub Actions' token service;
	// nil is a client through the proxy variables.
	HTTP *http.Client
}

// clock returns the configured clock, or the real one.
func (o Options) clock() clock.Clock {
	if o.Clock == nil {
		return clock.Real()
	}
	return o.Clock
}

// servesItem reports whether the commands take the PDK language i delivers.
func (o Options) servesItem(i milestone.Item) bool {
	if o.Serves == nil {
		return milestone.Current().Serves(i)
	}
	return o.Serves(i)
}

// httpClient returns the configured client, or one through the proxy
// variables.
func (o Options) httpClient() *http.Client {
	if o.HTTP == nil {
		return &http.Client{Transport: http.DefaultTransport}
	}
	return o.HTTP
}

// Specs returns the rows of the plugin noun.
func Specs(o Options) []command.Spec {
	return []command.Spec{
		{Path: []string{"plugin"}, Summary: "Build, test, publish and inspect WASM Plugins"},
		{
			Path: []string{"plugin", "init"}, Summary: "Scaffold a Plugin with tests (plugin generator)", Help: initHelp,
			Args: []command.Arg{{Name: "NAME", Usage: "The Plugin's name and directory"}},
			New:  func() command.Command { return &initCommand{opts: o} },
		},
		{
			Path: []string{"plugin", "build"}, Summary: "Compile to WASM, derive Capabilities, generate shims", Help: buildHelp(o) + o.filterHelp(buildFilterHelp),
			Args: []command.Arg{{Name: "DIR", Usage: "The Plugin project (default .)", Optional: true, Complete: command.CompleteFile}},
			New:  func() command.Command { return &buildCommand{opts: o} },
		},
		{
			Path: []string{"plugin", "test"}, Summary: "Test on ruralzd's wazero host", Help: testHelp,
			Args: []command.Arg{{Name: "DIR", Usage: "The Plugin project (default .)", Optional: true, Complete: command.CompleteFile}},
			New:  func() command.Command { return &testCommand{opts: o} },
		},
		{
			Path: []string{"plugin", "push"}, Summary: "Publish to OCI and sign", Help: pushHelp + o.filterHelp(pushFilterHelp),
			Args: []command.Arg{
				{Name: "REFERENCE", Usage: "The repository and tag to publish to"},
				{Name: "DIR", Usage: "The Plugin project (default .)", Optional: true, Complete: command.CompleteFile},
			},
			New: func() command.Command { return &pushCommand{opts: o} },
		},
		{
			Path: []string{"plugin", "inspect"}, Summary: "ABI, Phases, Capabilities, digest, signatures", Help: inspectHelp + o.filterHelp(inspectFilterHelp),
			Args: []command.Arg{{Name: "REFERENCE", Usage: "The Plugin artifact, by tag or digest"}},
			New:  func() command.Command { return &inspectCommand{opts: o} },
		},
	}
}

// projectDir returns the DIR argument, "." by default.
func projectDir(args []string) string {
	if len(args) > 0 && args[0] != "" {
		return args[0]
	}
	return "."
}

// initHelp is the paragraph of ruralz plugin init --help.
const initHelp = `Writes the Plugin project NAME/ from the --language scaffold: plugin.yaml,
the PDK project pinning the PDK version of this CLI, and tests/plugin.yaml,
a case that ruralz plugin test passes unchanged. NAME is the Plugin's name,
an RFC 1123 label; the directory must not exist or be empty.`

// initCommand is one run of ruralz plugin init.
type initCommand struct {
	opts     Options
	language string
}

// Flags binds --language.
func (c *initCommand) Flags(f *command.Flags) {
	usage := "The PDK language: " + c.opts.served()
	var notes []string
	for _, l := range languages() {
		switch {
		case !c.opts.servesItem(l.planned):
			notes = append(notes, l.name+" "+l.planned.Tag())
		case l.notice != "":
			notes = append(notes, l.name+" is experimental")
		}
	}
	if len(notes) > 0 {
		usage += " (" + strings.Join(notes, ", ") + ")"
	}
	f.String(&c.language, "language", "LANGUAGE", "", usage, command.CompleteNone)
}

// Run writes the scaffold.
func (c *initCommand) Run(_ context.Context, sio command.IO, args []string) error {
	if len(args) != 1 {
		return command.Usagef("ruralz plugin init takes NAME")
	}
	name := args[0]
	if !nameRE().MatchString(name) {
		return command.Usagef("NAME %q is no RFC 1123 label: lower-case letters, digits and hyphens, at most 63", name)
	}
	if c.language == "" {
		return command.Usagef("--language is required: %s", c.opts.served())
	}
	ok, planned := c.opts.serves(c.language)
	switch {
	case ok:
	case !planned.IsZero():
		return command.NoResultf("--language %s is %s and not in this build", c.language, planned.Tag())
	default:
		return command.Usagef("--language must be %s", c.opts.served())
	}
	entries, err := os.ReadDir(name)
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist): // It may hold files that init must not replace.
		return command.NoResultf("ruralz plugin init: %w", err)
	case len(entries) > 0:
		return command.NoResultf("%s exists and is not empty", name)
	}
	data := map[string]string{
		"Name": name, "GoPDKVersion": GoPDKVersion, "GoPDKSum": goPDKSum, "GoPDKModSum": goPDKModSum,
		"RustPDKVersion": RustPDKVersion, "RustToolchain": rustToolchain,
		"TypeScriptPDKVersion": TypeScriptPDKVersion, "EsbuildVersion": esbuildVersion, "TypeScriptVersion": typescriptVersion,
		"CSharpPDKVersion": csharp.Version, "CSharpPDKContentHash": csharp.ContentHash, "DotNetSDKVersion": csharp.SDKVersion,
	}
	root := path.Join("scaffold", c.language)
	var written []string
	err = fs.WalkDir(scaffolds, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel := strings.TrimSuffix(strings.TrimPrefix(p, root+"/"), ".tmpl")
		switch rel {
		case "gitignore":
			rel = ".gitignore"
		case "project.csproj":
			rel = name + ".csproj"
		}
		text, err := scaffolds.ReadFile(p)
		if err != nil {
			return err
		}
		tmpl, err := template.New(rel).Option("missingkey=error").Parse(string(text))
		if err != nil {
			return err
		}
		var b bytes.Buffer
		if err := tmpl.Execute(&b, data); err != nil {
			return err
		}
		out := filepath.Join(name, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(out), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(out, b.Bytes(), 0o600); err != nil {
			return err
		}
		written = append(written, out)
		return nil
	})
	if err != nil {
		return command.NoResultf("ruralz plugin init: %w", err)
	}
	for _, w := range written {
		_, _ = fmt.Fprintf(sio.Stdout, "created %s\n", filepath.ToSlash(w))
	}
	noteExperiment(sio, c.language)
	return nil
}

// buildHelp returns the paragraph of ruralz plugin build --help.
func buildHelp(o Options) string {
	if ok, _ := o.serves(LanguageCSharp); ok {
		return `Compiles the Plugin project DIR into DIR/build/<name>.wasm, with the tinygo
on PATH for Go, the cargo on PATH for Rust, the node on PATH for TypeScript,
whose packages it installs when some are missing, or the dotnet on PATH and
the WASI SDK of WASI_SDK_PATH for C#, which is experimental and does not
build on macOS. Then it checks the module as a Node's activation does: its
structure, Phase exports equal to phases and imports within capabilities.
Prints the module's digest, the Phases it exports and the Capabilities its
imports request; exits 1 when the compile or the check fails.`
	}
	if ok, _ := o.serves(LanguageTypeScript); ok {
		return `Compiles the Plugin project DIR into DIR/build/<name>.wasm, with the tinygo
on PATH for Go, the cargo on PATH for Rust or the node on PATH for
TypeScript, whose packages it installs when some are missing. Then it checks
the module as a Node's activation does: its structure, Phase exports equal
to phases and imports within capabilities. Prints the module's digest, the
Phases it exports and the Capabilities its imports request; exits 1 when the
compile or the check fails.`
	}
	return `Compiles the Plugin project DIR into DIR/build/<name>.wasm, with the tinygo
on PATH for Go or the cargo on PATH for Rust, then checks the module as a
Node's activation does: its structure, Phase exports equal to phases and
imports within capabilities. Prints the module's digest, the Phases it
exports and the Capabilities its imports request; exits 1 when the compile
or the check fails.`
}

// buildCommand is one run of ruralz plugin build.
type buildCommand struct {
	opts   Options
	output string
}

// Flags binds --output.
func (c *buildCommand) Flags(f *command.Flags) { f.Output(&c.output, "text", "text", "json") }

// Run builds and reports the module.
func (c *buildCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	p, err := c.opts.loadProject(ctx, sio, projectDir(args))
	if err != nil {
		return err
	}
	b, err := build(ctx, sio, c.opts, p)
	if err != nil {
		return err
	}
	filter := b.info.ABI == v1alpha1.PluginABIProxyWasm
	if c.output == "json" {
		out := map[string]any{
			"module": filepath.ToSlash(p.ModulePath()), "digest": b.digest, "size": len(b.module),
			"phases": b.info.Phases, "capabilities": b.info.Capabilities,
		}
		if filter {
			out["abi"], out["abiVersion"], out["unserved"] = b.info.ABI, b.info.FilterVersion, b.info.Unserved
		}
		return command.WriteJSON(sio.Stdout, out)
	}
	_, _ = fmt.Fprintf(sio.Stdout, "%s: %d bytes, %s\n", filepath.ToSlash(p.ModulePath()), len(b.module), b.digest)
	if filter {
		_, _ = fmt.Fprintf(sio.Stdout, "abi: %s %s\n", b.info.ABI, b.info.FilterVersion)
	}
	_, _ = fmt.Fprintf(sio.Stdout, "phases: %s\ncapabilities: %s\n", join(b.info.Phases), join(b.info.Capabilities))
	return nil
}

// join lists values comma-separated, "none" for none.
func join[T ~string](vs []T) string {
	if len(vs) == 0 {
		return "none"
	}
	s := make([]string, len(vs))
	for i, v := range vs {
		s[i] = string(v)
	}
	return strings.Join(s, ", ")
}

// built is a compiled and checked module.
type built struct {
	module []byte
	digest string
	info   pluginhost.ModuleInfo
}

// build compiles p and checks its module as a Node's activation does,
// writing it to p.ModulePath(), and the script of a TypeScript Plugin beside
// it. A compile that fails, and a module the check refuses, print why and
// exit 1; a missing toolchain exits 2.
func build(ctx context.Context, sio command.IO, o Options, p *Project) (built, error) {
	var module, script []byte
	var err error
	switch {
	case p.Module != "":
		module, err = readModule(p)
	case o.Compile != nil:
		module, err = o.Compile(ctx, sio, p)
	case p.Language == LanguageTypeScript:
		var out typescript.Output
		out, err = typescript.Build(ctx, typescript.Project{Dir: p.Dir, Capabilities: p.Spec.Capabilities, Stderr: sio.Stderr})
		module, script = out.Module, out.Script
	default:
		module, err = runToolchain(ctx, sio, p)
	}
	if err != nil {
		var exit *command.ExitError
		if errors.As(err, &exit) {
			return built{}, err
		}
		_, _ = fmt.Fprintf(sio.Stderr, "ruralz plugin: the %s build of %s failed: %v\n", p.Language, p.Name, err)
		return built{}, command.Negative()
	}
	if script != nil {
		// The positions of the script's errors are in this file.
		if err := p.write(typescript.ScriptName, script); err != nil {
			return built{}, err
		}
	}
	if err := p.write(filepath.Base(p.ModulePath()), module); err != nil {
		return built{}, err
	}
	info, err := pluginhost.Inspect(module)
	if err == nil {
		err = pluginhost.CheckModule(module, &p.Spec)
	}
	if err != nil {
		// A coded error prints as "<code>: <cause>".
		_, _ = fmt.Fprintf(sio.Stderr, "%s: %v\n", filepath.ToSlash(p.ModulePath()), err)
		return built{}, command.Negative()
	}
	warnUnserved(sio, info)
	sum := sha256.Sum256(module)
	return built{module: module, digest: "sha256:" + hex.EncodeToString(sum[:]), info: info}, nil
}

// runToolchain compiles p, whose language is not TypeScript, with that
// language's toolchain on PATH, which writes its output to the standard error;
// a missing toolchain exits 2.
func runToolchain(ctx context.Context, sio command.IO, p *Project) ([]byte, error) {
	switch p.Language {
	case LanguageGo:
		if p.Spec.ABI == v1alpha1.PluginABIProxyWasm {
			return buildGoFilter(ctx, sio, p)
		}
		tinygo, err := exec.LookPath("tinygo")
		if err != nil {
			return nil, command.NoResultf("tinygo is not on PATH: a Go Plugin builds with TinyGo")
		}
		return buildGo(ctx, sio, p, nil, tinygo, "build", "-target=wasip1", "-buildmode=c-shared", "-no-debug")
	case LanguageRust:
		cargo, err := exec.LookPath("cargo")
		if err != nil {
			return nil, command.NoResultf("cargo is not on PATH: a Rust Plugin builds with cargo")
		}
		triple := rustTarget
		if p.Spec.ABI == v1alpha1.PluginABIProxyWasm {
			triple = filterRustTarget
		}
		cmd := exec.CommandContext(ctx, cargo, "build", "--release", "--target", triple) //nolint:gosec // G204: the toolchain on PATH on the user's project.
		cmd.Dir, cmd.Stdout, cmd.Stderr = p.Dir, sio.Stderr, sio.Stderr
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		target := filepath.Join(p.Dir, "target")
		if dir, ok := sio.LookupEnv("CARGO_TARGET_DIR"); ok && dir != "" {
			target = dir
		}
		mod := filepath.Join(target, triple, "release", strings.ReplaceAll(p.Name, "-", "_")+".wasm")
		b, err := os.ReadFile(mod) //nolint:gosec // G304: the module cargo just wrote.
		if err != nil {
			return nil, fmt.Errorf("cargo wrote no %s: the crate's name must be the Plugin's: %w", mod, err)
		}
		return b, nil
	case LanguageCSharp:
		noteExperiment(sio, p.Language)
		return csharp.Build(ctx, csharp.Project{
			Dir: p.Dir, Capabilities: p.Spec.Capabilities, GOOS: sio.GOOS, GOARCH: runtime.GOARCH, Environ: sio.Environ, Stderr: sio.Stderr,
		})
	}
	return nil, command.NoResultf("ruralz plugin: language %q", p.Language)
}

// buildGo compiles the Go package in p's directory with compiler, whose build
// command is args, under the environment with env added, and returns the
// module. The compiler writes it into a temporary folder, which is gone when
// the command ends: in the project it would follow a link that is there.
func buildGo(ctx context.Context, sio command.IO, p *Project, env []string, compiler string, args ...string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "ruralz-plugin-")
	if err != nil {
		return nil, command.NoResultf("ruralz plugin: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	out, err := filepath.Abs(filepath.Join(dir, filepath.Base(p.ModulePath())))
	if err != nil {
		return nil, command.NoResultf("ruralz plugin: %w", err)
	}
	cmd := exec.CommandContext(ctx, compiler, append(args, "-o", out, ".")...) //nolint:gosec // G204: the toolchain on PATH on the user's project.
	cmd.Dir, cmd.Stdout, cmd.Stderr = p.Dir, sio.Stderr, sio.Stderr
	cmd.Env = append(cmd.Environ(), env...)
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return os.ReadFile(out) //nolint:gosec // G304: the module the compiler just wrote.
}

// specOf returns p's Plugin spec with the image ref.
func specOf(p *Project, image string) v1alpha1.PluginSpec {
	s := p.Spec
	s.Image = image
	return s
}

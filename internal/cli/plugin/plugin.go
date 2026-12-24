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
// ruralz.plugin-project.v1: the Plugin's name, its PDK language, go or
// rust, and its spec without the image (abi, phases, capabilities,
// configSchema, limits). init writes one from the language's scaffold,
// pinning the PDK version this CLI ships with. build compiles it, with the
// tinygo on PATH for Go (wasip1, c-shared) or the cargo on PATH for Rust
// (wasm32-unknown-unknown), into build/<name>.wasm, then checks the module
// as a Node's activation does (pluginhost.CheckModule) and prints the
// Phases it exports and the Capabilities its imports request
// (pluginhost.Inspect). test builds and runs the project's tests/*.yaml
// cases on the in-process harness (cases.go). push builds, signs and
// publishes the module (push.go); inspect reads a published one
// (inspect.go).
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
	"strings"
	"text/template"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The PDK versions init pins, the ones this CLI ships with: the Go PDK's
// tag sdk/go/<GoPDKVersion> and the ruralz-pdk crate's version, held equal
// to sdk/go/pdk.Version and sdk/rust/Cargo.toml by the package's tests.
const (
	GoPDKVersion   = "v1.0.0"
	RustPDKVersion = "1.0.0"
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
	// Compile replaces the toolchain run of build, test and push, building
	// p's module; nil runs tinygo or cargo. Tests set it.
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
			New:  func() command.Command { return &initCommand{} },
		},
		{
			Path: []string{"plugin", "build"}, Summary: "Compile to WASM, derive Capabilities, generate shims", Help: buildHelp,
			Args: []command.Arg{{Name: "DIR", Usage: "The Plugin project (default .)", Optional: true, Complete: command.CompleteFile}},
			New:  func() command.Command { return &buildCommand{opts: o} },
		},
		{
			Path: []string{"plugin", "test"}, Summary: "Test on ruralzd's wazero host", Help: testHelp,
			Args: []command.Arg{{Name: "DIR", Usage: "The Plugin project (default .)", Optional: true, Complete: command.CompleteFile}},
			New:  func() command.Command { return &testCommand{opts: o} },
		},
		{
			Path: []string{"plugin", "push"}, Summary: "Publish to OCI and sign", Help: pushHelp,
			Args: []command.Arg{
				{Name: "REFERENCE", Usage: "The repository and tag to publish to"},
				{Name: "DIR", Usage: "The Plugin project (default .)", Optional: true, Complete: command.CompleteFile},
			},
			New: func() command.Command { return &pushCommand{opts: o} },
		},
		{
			Path: []string{"plugin", "inspect"}, Summary: "ABI, Phases, Capabilities, digest, signatures", Help: inspectHelp,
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
	language string
}

// Flags binds --language.
func (c *initCommand) Flags(f *command.Flags) {
	f.String(&c.language, "language", "LANGUAGE", "", "The PDK language: rust or go (typescript Planned (M3), csharp Planned (M4))", command.CompleteNone)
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
	switch c.language {
	case LanguageGo, LanguageRust:
	case "":
		return command.Usagef("--language is required: rust or go")
	default:
		if m := plannedLanguages()[c.language]; m != "" {
			return command.NoResultf("--language %s is Planned (%s) and not in this build", c.language, m)
		}
		return command.Usagef("--language must be rust or go")
	}
	if entries, err := os.ReadDir(name); err == nil && len(entries) > 0 {
		return command.NoResultf("%s exists and is not empty", name)
	}
	data := map[string]string{
		"Name": name, "GoPDKVersion": GoPDKVersion, "GoPDKSum": goPDKSum, "GoPDKModSum": goPDKModSum,
		"RustPDKVersion": RustPDKVersion, "RustToolchain": rustToolchain,
	}
	root := path.Join("scaffold", c.language)
	var written []string
	err := fs.WalkDir(scaffolds, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel := strings.TrimSuffix(strings.TrimPrefix(p, root+"/"), ".tmpl")
		if rel == "gitignore" {
			rel = ".gitignore"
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
	return nil
}

// buildHelp is the paragraph of ruralz plugin build --help.
const buildHelp = `Compiles the Plugin project DIR into DIR/build/<name>.wasm, with the tinygo
on PATH for Go or the cargo on PATH for Rust, then checks the module as a
Node's activation does: its structure, Phase exports equal to phases and
imports within capabilities. Prints the module's digest, the Phases it
exports and the Capabilities its imports request; exits 1 when the compile
or the check fails.`

// buildCommand is one run of ruralz plugin build.
type buildCommand struct {
	opts   Options
	output string
}

// Flags binds --output.
func (c *buildCommand) Flags(f *command.Flags) { f.Output(&c.output, "text", "text", "json") }

// Run builds and reports the module.
func (c *buildCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	p, err := loadProject(ctx, sio, projectDir(args))
	if err != nil {
		return err
	}
	b, err := build(ctx, sio, c.opts, p)
	if err != nil {
		return err
	}
	if c.output == "json" {
		return command.WriteJSON(sio.Stdout, map[string]any{
			"module": filepath.ToSlash(p.ModulePath()), "digest": b.digest, "size": len(b.module),
			"phases": b.info.Phases, "capabilities": b.info.Capabilities,
		})
	}
	_, _ = fmt.Fprintf(sio.Stdout, "%s: %d bytes, %s\nphases: %s\ncapabilities: %s\n", filepath.ToSlash(p.ModulePath()), len(b.module), b.digest,
		join(b.info.Phases), join(b.info.Capabilities))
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
// writing it to p.ModulePath(). A compile that fails, and a module the
// check refuses, print why and exit 1; a missing toolchain exits 2.
func build(ctx context.Context, sio command.IO, o Options, p *Project) (built, error) {
	compile := o.Compile
	if compile == nil {
		compile = runToolchain
	}
	module, err := compile(ctx, sio, p)
	if err != nil {
		var exit *command.ExitError
		if errors.As(err, &exit) {
			return built{}, err
		}
		_, _ = fmt.Fprintf(sio.Stderr, "ruralz plugin: the %s build of %s failed: %v\n", p.Language, p.Name, err)
		return built{}, command.Negative()
	}
	if err := os.MkdirAll(filepath.Dir(p.ModulePath()), 0o750); err != nil {
		return built{}, command.NoResultf("ruralz plugin: %w", err)
	}
	if err := os.WriteFile(p.ModulePath(), module, 0o600); err != nil {
		return built{}, command.NoResultf("ruralz plugin: %w", err)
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
	sum := sha256.Sum256(module)
	return built{module: module, digest: "sha256:" + hex.EncodeToString(sum[:]), info: info}, nil
}

// runToolchain compiles p with its language's toolchain on PATH, which
// writes its output to the standard error; a missing toolchain exits 2.
func runToolchain(ctx context.Context, sio command.IO, p *Project) ([]byte, error) {
	switch p.Language {
	case LanguageGo:
		tinygo, err := exec.LookPath("tinygo")
		if err != nil {
			return nil, command.NoResultf("tinygo is not on PATH: a Go Plugin builds with TinyGo")
		}
		if err := os.MkdirAll(filepath.Dir(p.ModulePath()), 0o750); err != nil {
			return nil, command.NoResultf("ruralz plugin: %w", err)
		}
		out, err := filepath.Abs(p.ModulePath())
		if err != nil {
			return nil, command.NoResultf("ruralz plugin: %w", err)
		}
		cmd := exec.CommandContext(ctx, tinygo, "build", "-target=wasip1", "-buildmode=c-shared", "-no-debug", "-o", out, ".") //nolint:gosec // G204: the toolchain on PATH on the user's project.
		cmd.Dir, cmd.Stdout, cmd.Stderr = p.Dir, sio.Stderr, sio.Stderr
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		return os.ReadFile(out) //nolint:gosec // G304: the module TinyGo just wrote.
	case LanguageRust:
		cargo, err := exec.LookPath("cargo")
		if err != nil {
			return nil, command.NoResultf("cargo is not on PATH: a Rust Plugin builds with cargo")
		}
		cmd := exec.CommandContext(ctx, cargo, "build", "--release", "--target", rustTarget) //nolint:gosec // G204: the toolchain on PATH on the user's project.
		cmd.Dir, cmd.Stdout, cmd.Stderr = p.Dir, sio.Stderr, sio.Stderr
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		target := filepath.Join(p.Dir, "target")
		if dir, ok := sio.LookupEnv("CARGO_TARGET_DIR"); ok && dir != "" {
			target = dir
		}
		mod := filepath.Join(target, rustTarget, "release", strings.ReplaceAll(p.Name, "-", "_")+".wasm")
		b, err := os.ReadFile(mod) //nolint:gosec // G304: the module cargo just wrote.
		if err != nil {
			return nil, fmt.Errorf("cargo wrote no %s: the crate's name must be the Plugin's: %w", mod, err)
		}
		return b, nil
	}
	return nil, command.NoResultf("ruralz plugin: language %q", p.Language)
}

// specOf returns p's Plugin spec with the image ref.
func specOf(p *Project, image string) v1alpha1.PluginSpec {
	s := p.Spec
	s.Image = image
	return s
}

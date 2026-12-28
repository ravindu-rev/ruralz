// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package typescript is the toolchain of a TypeScript Plugin project
// (docs/architecture/05-wasm-plugin-system.md "Import shim"). Build runs
// bundle.mjs on the author's Node.js, which checks the project's types with
// the project's own TypeScript and bundles src/plugin.ts with its own
// esbuild, then links the bundle into the engine of its @ruralz/pdk
// (internal/cli/wasmlink). As cargo and the Go command fetch what a project
// builds with, Build installs a project's packages when some are missing.
//
// The module imports a Host Function when the Plugin declares its Capability
// and the script or the engine calls it, so its imports state what the Plugin
// does, as those of a Go or a Rust Plugin do. A function that returns
// ERR_DENIED takes the place of every other one.
package typescript

import (
	"bytes"
	"context"
	_ "embed" // bundle.mjs.
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// PDK is the npm package of the TypeScript PDK.
const PDK = "@ruralz/pdk"

// ScriptName is the file that the positions of a script's errors name.
const ScriptName = "plugin.js"

// bundler is the program Node.js runs.
//
//go:embed bundle.mjs
var bundler []byte

// Project is a TypeScript Plugin project.
type Project struct {
	// Dir is its directory, which holds package.json, tsconfig.json and
	// src/plugin.ts.
	Dir string
	// Capabilities are those the Plugin declares.
	Capabilities []v1alpha1.Capability
	// Stderr receives what the tools print, and Build's warnings.
	Stderr io.Writer
}

// Output is what Build makes of a project.
type Output struct {
	// Module is the Plugin's module.
	Module []byte
	// Script is the JavaScript the module runs, the text of ScriptName.
	Script []byte
}

// answer is what the bundler writes: Missing, or all else.
type answer struct {
	// Missing are the packages the project does not have.
	Missing []string `json:"missing"`
	// Script is the bundle.
	Script string `json:"script"`
	// Exports are the names the bundle exports.
	Exports []string `json:"exports"`
	// Imports are the engine's modules the bundle calls into.
	Imports []string `json:"imports"`
	// Engine is the file of the PDK's engine.
	Engine string `json:"engine"`
}

// Build builds the module of p: the same project with the same packages gives
// the same bytes, wherever both are. A missing tool or package is a
// command.ExitError that exits 2. Any other error is of a project that does
// not build, for which the tools have given the reason on p.Stderr.
func Build(ctx context.Context, p Project) (Output, error) {
	node, err := exec.LookPath("node")
	if err != nil {
		return Output{}, command.NoResultf("node is not on PATH: a TypeScript Plugin builds with Node.js")
	}
	a, err := bundle(ctx, node, p)
	if err != nil {
		return Output{}, err
	}
	if len(a.Missing) > 0 {
		if err := install(ctx, p, a.Missing); err != nil {
			return Output{}, err
		}
		if a, err = bundle(ctx, node, p); err != nil {
			return Output{}, err
		}
	}
	if len(a.Missing) > 0 {
		return Output{}, command.NoResultf("%s does not depend on %s, which a TypeScript Plugin builds with", filepath.Join(p.Dir, "package.json"), strings.Join(a.Missing, " and "))
	}
	engine, err := os.ReadFile(a.Engine)
	if err != nil {
		return Output{}, err
	}
	module, err := link(p, a, engine)
	if err != nil {
		return Output{}, err
	}
	return Output{Module: module, Script: []byte(a.Script)}, nil
}

// bundle runs the bundler in p.Dir.
func bundle(ctx context.Context, node string, p Project) (*answer, error) {
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, node, "--input-type=module", "-")
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = p.Dir, bytes.NewReader(bundler), &out, p.Stderr
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	var a answer
	if err := json.Unmarshal(out.Bytes(), &a); err != nil {
		return nil, fmt.Errorf("node wrote no bundle: %w", err)
	}
	return &a, nil
}

// PDKVersion returns the version of the PDK that the project in dir builds
// with: as Node.js resolves a package, that of the nearest node_modules which
// has it, from the project's directory upward.
func PDKVersion(dir string) (string, error) {
	at, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	// Node.js runs in the directory itself, not at a link to it.
	if resolved, err := filepath.EvalSymlinks(at); err == nil {
		at = resolved
	}
	for {
		file := filepath.Join(at, "node_modules", filepath.FromSlash(PDK), "package.json")
		data, err := os.ReadFile(file) //nolint:gosec // G304: the package of the user's project.
		switch {
		case err == nil:
			var pkg struct {
				Version string `json:"version"`
			}
			if err := json.Unmarshal(data, &pkg); err != nil {
				return "", fmt.Errorf("%s: %w", file, err)
			}
			if pkg.Version == "" {
				return "", fmt.Errorf("%s has no version", file)
			}
			return pkg.Version, nil
		case !errors.Is(err, fs.ErrNotExist):
			return "", err
		}
		parent := filepath.Dir(at)
		if parent == at {
			return "", fmt.Errorf("%s has no installed %s", dir, PDK)
		}
		at = parent
	}
}

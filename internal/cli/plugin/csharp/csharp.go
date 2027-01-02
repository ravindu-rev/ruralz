// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package csharp is the toolchain of a C# Plugin project
// (docs/architecture/05-wasm-plugin-system.md "C# PDK"). Build runs the .NET
// SDK of the author's machine, which restores the packages that the project's
// packages.lock.json lists, each held to its digest there, and compiles the
// project with the compiler among them. The module that the SDK links is for
// WASI 0.2, so Build gives it the shims by which it runs on a Node
// (internal/cli/wasmlink).
//
// The compiler is NativeAOT-LLVM, an experiment of Microsoft, and so is the PDK:
// Notice says so wherever the CLI offers it.
package csharp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/wasmlink"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// PDK is the NuGet package of the C# PDK.
const PDK = "Ruralz.Pdk"

// What ruralz plugin init pins: the version of the PDK that this CLI ships
// with and the content hash of its package, as NuGet writes it into a lock
// file, and the .NET SDK that the PDK is built and tested with. The first two
// are the package's that releasekit builds from sdk/dotnet, which it checks;
// this package's tests hold the versions to sdk/dotnet.
const (
	Version     = "0.1.0"
	ContentHash = "x7ixK3VMYCvRy/MgdqsgtHw50gczJvjJmuMl2Oqb/FckSDWg8e5Dcpvf/OtUTbT2EpQlcj2ztW4yFxt+/3jrCw=="
	SDKVersion  = "10.0.401"
)

// Notice is what the CLI says of C# when it makes a project and when it builds
// one.
const Notice = "the C# PDK is experimental: its compiler, NativeAOT-LLVM, is an experiment of Microsoft that may change or end, and runs on Windows x64 and on Linux x64 and arm64"

// CopyGuide is the section of the documentation that says how a project takes
// the packages of the compiler from the copy that the repository of Ruralz
// keeps, for the day when their feed no longer has them.
const CopyGuide = "https://github.com/ravindu-rev/ruralz/blob/main/docs/architecture/05-wasm-plugin-system.md#a-copy-of-the-compiler"

// The files of a project that Build reads and writes.
const (
	// lockFile lists the project's packages with their versions and digests.
	lockFile = "packages.lock.json"
	// moduleFile is the module that the SDK links, below the directory of the
	// project's intermediate output. The name needs no escape on a command line
	// of MSBuild.
	moduleFile = "obj/ruralz/plugin.wasm"
)

// Project is a C# Plugin project.
type Project struct {
	// Dir is its directory, which holds one project file and its
	// packages.lock.json.
	Dir string
	// Capabilities are those the Plugin declares.
	Capabilities []v1alpha1.Capability
	// GOOS and GOARCH are the platform that Build runs on.
	GOOS, GOARCH string
	// Environ is the environment of the tools, in os.Environ form; empty is
	// that of the process.
	Environ []string
	// Stderr receives what the tools print.
	Stderr io.Writer
}

// Build builds the module of p: the same sources with the same packages and
// tools give the same bytes, wherever they are. A missing tool, or one of
// another version, is a command.ExitError that exits 2. Any other error is of a
// project that does not build, for which the tools have given the reason on
// p.Stderr.
func Build(ctx context.Context, p Project) ([]byte, error) {
	if err := CheckPlatform(p.GOOS, p.GOARCH); err != nil {
		return nil, err
	}
	tool, err := exec.LookPath("dotnet")
	if err != nil {
		return nil, command.NoResultf("dotnet is not on PATH: a C# Plugin builds with the .NET SDK %s: install it from %s", SDKVersion, sdkDownloads)
	}
	sdk := dotnet{tool: tool, dir: p.Dir, environ: environ(p.Environ), stderr: p.Stderr}
	if err := sdk.checkVersion(ctx); err != nil {
		return nil, err
	}
	lock := filepath.Join(p.Dir, lockFile)
	if _, err := os.Stat(lock); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, command.NoResultf("%s has no %s, which pins the packages of a C# Plugin: dotnet restore --use-lock-file writes it", p.Dir, lockFile)
		}
		return nil, command.NoResult(err)
	}
	if err := sdk.run(ctx, "restore", "--locked-mode", "--disable-build-servers"); err != nil {
		return nil, fmt.Errorf("the restore of its packages: %w: if the feed no longer has the compiler, take its packages from the copy: %s", err, CopyGuide)
	}
	if err := sdk.checkWASI(ctx); err != nil {
		return nil, err
	}

	// A project that writes no module must not find the one of an earlier build.
	linked := filepath.Join(p.Dir, filepath.FromSlash(moduleFile))
	if err := os.Remove(linked); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, command.NoResult(err)
	}
	if err := sdk.run(ctx, "publish", "--configuration", "Release", "--no-restore", "--disable-build-servers", "-p:RuralzModulePath="+moduleFile); err != nil {
		return nil, err
	}
	module, err := os.ReadFile(linked) //nolint:gosec // G304: the module the SDK just wrote.
	if err != nil {
		return nil, fmt.Errorf("the .NET SDK wrote no module, as it does for the RuntimeIdentifier wasi-wasm: %w", err)
	}
	return wasmlink.LinkWASI(module, wasmlink.WASIOptions{
		Clock:  slices.Contains(p.Capabilities, v1alpha1.CapabilityClockRead),
		Random: slices.Contains(p.Capabilities, v1alpha1.CapabilityRandomRead),
		Log:    slices.Contains(p.Capabilities, v1alpha1.CapabilityLogWrite),
	})
}

// CheckPlatform refuses a platform that the compiler has no program for.
func CheckPlatform(goos, goarch string) error {
	platform := goos + "/" + goarch
	switch platform {
	case "windows/amd64", "linux/amd64", "linux/arm64":
		return nil
	}
	if goos == "darwin" {
		platform = "macOS"
	}
	return command.NoResultf("a C# Plugin does not build on %s: its compiler, NativeAOT-LLVM, runs on Windows x64 and on Linux x64 and arm64", platform)
}

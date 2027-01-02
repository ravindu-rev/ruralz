// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package csharp

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// Where an author gets the tools of a build.
const (
	sdkDownloads  = "https://dotnet.microsoft.com/download/dotnet/10.0"
	wasiDownloads = "https://github.com/WebAssembly/wasi-sdk/releases/tag/wasi-sdk-"
)

// wasiSDKPath is the variable with the directory of the WASI SDK, which the
// compiler's build files read.
const wasiSDKPath = "WASI_SDK_PATH"

// dotnet is the .NET SDK of a build.
type dotnet struct {
	// tool is the program dotnet.
	tool string
	// dir is the project's directory, in which dotnet finds the project and
	// global.json, its own or that of a directory above.
	dir     string
	environ []string
	stderr  io.Writer
}

// environ returns the environment env, the process's own when it is empty, for
// the .NET SDK. A build of a Plugin sends Microsoft no telemetry and asks no feed
// for the newest manifests of .NET's workloads, which a build fetches in the
// background once a day. Where it is the first use of the SDK on a machine, it
// leaves the machine as it is: that use would add the directory of .NET's global
// tools to the PATH of the user and make a certificate for the web servers of
// ASP.NET Core.
func environ(env []string) []string {
	if len(env) == 0 {
		env = os.Environ()
	}
	return append(slices.Clone(env),
		"DOTNET_CLI_TELEMETRY_OPTOUT=1",
		"DOTNET_NOLOGO=1",
		"DOTNET_ADD_GLOBAL_TOOLS_TO_PATH=false",
		"DOTNET_GENERATE_ASPNET_CERTIFICATE=false",
		"DOTNET_CLI_WORKLOAD_UPDATE_NOTIFY_DISABLE=true",
	)
}

// run runs dotnet with args on the project. Everything that it prints goes to
// the standard error of the build.
func (d dotnet) run(ctx context.Context, args ...string) error {
	return d.runTo(ctx, d.stderr, args...)
}

// query returns what dotnet prints with args, without space around it. What it
// prints when it fails goes to the standard error of the build.
func (d dotnet) query(ctx context.Context, args ...string) (string, error) {
	var out bytes.Buffer
	if err := d.runTo(ctx, &out, args...); err != nil {
		_, _ = d.stderr.Write(out.Bytes())
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// runTo runs dotnet with args and its standard output on w.
func (d dotnet) runTo(ctx context.Context, w io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, d.tool, args...) //nolint:gosec // G204: the toolchain on PATH on the user's project.
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = d.dir, d.environ, w, d.stderr
	return cmd.Run()
}

// checkVersion refuses a .NET SDK that the PDK does not build with. dotnet
// takes the one that global.json pins, and fails where that one is not
// installed.
func (d dotnet) checkVersion(ctx context.Context) error {
	version, err := d.query(ctx, "--version")
	if err != nil {
		return command.NoResultf("dotnet has no .NET SDK for %s (%w): a C# Plugin builds with the one that its global.json pins, %s in a new project: install it from %s", d.dir, err, SDKVersion, sdkDownloads)
	}
	if !buildsWith(version) {
		return command.NoResultf("dotnet takes the .NET SDK %s for %s: a C# Plugin builds with %s or a later 10.0: pin one in its global.json, and install it from %s", version, d.dir, SDKVersion, sdkDownloads)
	}
	return nil
}

// buildsWith reports whether the PDK builds with the .NET SDK version: one of
// the same major and minor version that is not older than SDKVersion, whose C#
// compiler the PDK's source generator is made for.
func buildsWith(version string) bool {
	split := strings.LastIndexByte(SDKVersion, '.') + 1
	patch, ok := strings.CutPrefix(version, SDKVersion[:split])
	if !ok {
		return false
	}
	// A preview has a suffix, which begins with a hyphen.
	patch, _, _ = strings.Cut(patch, "-")
	have, err := strconv.Atoi(patch)
	least, _ := strconv.Atoi(SDKVersion[split:])
	return err == nil && have >= least
}

// checkWASI refuses another WASI SDK than the one that the project's PDK names,
// and gives the tools the absolute path of its directory: they run in the
// project's.
func (d *dotnet) checkWASI(ctx context.Context) error {
	want, err := d.query(ctx, "msbuild", "-nologo", "-nodeReuse:false", "-getProperty:RuralzWasiSdkVersion")
	if err != nil {
		return err
	}
	if want == "" {
		return command.NoResultf("the project in %s has no reference to the package %s, which a C# Plugin builds with", d.dir, PDK)
	}
	major, _, _ := strings.Cut(want, ".")
	install := "a C# Plugin builds with WASI SDK " + want + ": install it from " + wasiDownloads + major + " and set " + wasiSDKPath + " to its directory"
	dir := lookup(d.environ, wasiSDKPath)
	if dir == "" {
		return command.NoResultf("%s is not set: %s", wasiSDKPath, install)
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return command.NoResult(err)
	}
	text, err := os.ReadFile(filepath.Join(dir, "VERSION")) //nolint:gosec // G304: a file of the WASI SDK that the user names.
	if err != nil {
		return command.NoResultf("%s names no WASI SDK (%w): %s", wasiSDKPath, err, install)
	}
	// The version is the first word of the file.
	if have := append(strings.Fields(string(text)), "of no version")[0]; have != want {
		return command.NoResultf("%s names WASI SDK %s: %s", wasiSDKPath, have, install)
	}
	d.environ = append(d.environ, wasiSDKPath+"="+dir)
	return nil
}

// lookup returns the value of the variable name in env, as a program that gets
// env reads it: of several the last one, and on Windows by its name in any case.
func lookup(env []string, name string) string {
	for _, kv := range slices.Backward(env) {
		key, value, ok := strings.Cut(kv, "=")
		if ok && (key == name || runtime.GOOS == "windows" && strings.EqualFold(key, name)) {
			return value
		}
	}
	return ""
}

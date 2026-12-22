// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// The platform a Go Plugin is built for, as `ruralz plugin build` runs
// TinyGo (docs/architecture/05-wasm-plugin-system.md, "Plugin commands").
const (
	pluginOS   = "wasip1"
	pluginArch = "wasm"
)

// goListModule lists the packages of the Go module in dir and what they
// link for a Plugin's platform. GOWORK=off keeps a workspace file above dir
// out of the module's own requirements.
func goListModule(ctx context.Context, dir string) ([]goPackage, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-deps", "-test=false", "-json=ImportPath,Standard,Dir,Module,Imports", "./...")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS="+pluginOS, "GOARCH="+pluginArch, "CGO_ENABLED=0", "GOWORK=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list in %s for %s/%s: %w: %s", dir, pluginOS, pluginArch, err, strings.TrimSpace(stderr.String()))
	}
	return decodePackages(bytes.NewReader(out))
}

// goModuleResult is the gate's result on a Go PDK.
type goModuleResult struct {
	// title is the PDK's module path; its version is the tag's that
	// publishes it.
	title    string
	findings []string
	// modules are the third-party modules its packages link, by path.
	modules []moduleNotice
}

// analyzeGoModule applies the Go gates to what the packages of a PDK's
// module link and collects the legal texts of the third-party modules.
func analyzeGoModule(pkgs []goPackage, read dirReader) (goModuleResult, error) {
	var res goModuleResult
	for _, p := range pkgs {
		if p.Module != nil && p.Module.Main {
			res.title = p.Module.Path
			break
		}
	}
	if res.title == "" {
		return goModuleResult{}, errors.New("go list reported no package of the module itself")
	}
	a, err := analyze(target{binary: res.title, goos: pluginOS, goarch: pluginArch}, pkgs, read)
	if err != nil {
		return goModuleResult{}, err
	}
	res.findings, res.modules = a.findings, a.modules
	return res, nil
}

// runGoModule applies the Go gates to a Go PDK and, when asked and they
// passed, writes its package's notices or compares the committed ones.
func runGoModule(ctx context.Context, o options) (findings, summary []string, err error) {
	if o.listModule == nil {
		o.listModule = goListModule
	}
	pkgs, err := o.listModule(ctx, o.gomod)
	if err != nil {
		return nil, nil, err
	}
	res, err := analyzeGoModule(pkgs, readLegal)
	if err != nil {
		return nil, nil, err
	}
	if len(res.findings) > 0 {
		return sortedUnique(res.findings), nil, nil
	}
	return finishPackage(o, res.title, fmt.Sprintf("depgate: G2 and G3 pass over the %d third-party modules %s links for %s/%s", len(res.modules), res.title, pluginOS, pluginArch),
		func(notice string) packageNotices {
			return packageNotices{thirdParty: renderModuleThirdParty(res), notice: renderModuleNotice(res, notice)}
		})
}

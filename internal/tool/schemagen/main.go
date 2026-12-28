// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command schemagen generates the authoring and rendered views of the JSON
// Schema of one configuration apiVersion from the Go types of its source
// package, pkg/config/v1alpha1 or pkg/config/v1beta1. The run of the package
// whose field set is the hub form's, pkg/config/v1alpha1, also generates the
// Kubernetes CustomResourceDefinitions of deploy/crds, through the rendered
// view of every apiVersion the release serves (internal/milestone), and the
// served-feature table internal/config/registry/planned_gen.go, from the
// types' +ruralz:planned markers, checked against what the release serves. It
// runs through `go generate` in each source package's directory and uses
// only the standard library and this module.
package main

import (
	"errors"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

func main() {
	src := flag.String("src", ".", "directory of the Go sources of one configuration version, such as pkg/config/v1beta1")
	out := flag.String("out", "", "output directory for the version's schema files")
	registry := flag.String("registry", "", "directory of internal/config/registry: the served-feature table "+plannedFile+" is written there; "+hubOnly)
	manifests := flag.String("crds", "", "output directory for "+crdFile+" and "+checksFile+"; "+hubOnly)
	flag.Parse()
	if err := run(*src, *out, *registry, *manifests, milestone.Released()); err != nil {
		fmt.Fprintln(os.Stderr, "schemagen:", err)
		os.Exit(1)
	}
}

// hubOnly says whose run writes the served-feature table and the
// CustomResourceDefinitions.
const hubOnly = "required for pkg/config/v1alpha1, whose field set the hub form has, and for no other version"

// outputs maps each view to its file name.
func outputs() map[view]string {
	return map[view]string{
		authoring: "authoring.schema.json",
		rendered:  "rendered.schema.json",
	}
}

// run generates the version whose sources are in src: both schema views
// into out and, for the hub's version, the served-feature table into
// registry and the CustomResourceDefinitions of every version that release
// serves, with the list of the checks they do not hold, into manifests.
// Every output is computed before the first is written, so a marker refused
// for release, in either version, leaves the committed files as they were.
func run(src, out, registry, manifests string, release milestone.Serving) error {
	if out == "" {
		return errors.New("-out is required")
	}
	in, err := readInput(src)
	if err != nil {
		return err
	}
	switch {
	case in.hub != (registry != ""):
		return errors.New("-registry is " + hubOnly)
	case in.hub != (manifests != ""):
		return errors.New("-crds is " + hubOnly)
	}
	files := map[string][]byte{}
	for v, name := range outputs() {
		data, err := generate(in, v)
		if err != nil {
			return fmt.Errorf("%s view: %w", v, err)
		}
		files[filepath.Join(out, name)] = data
	}
	rows, err := plannedTable(in, release)
	if err != nil {
		return fmt.Errorf("served-feature table: %w", err)
	}
	dirs := []string{out}
	if in.hub {
		served, err := definedVersions(src, release)
		if err != nil {
			return fmt.Errorf("custom resource definitions: %w", err)
		}
		definitions, list, err := crds(served)
		if err != nil {
			return fmt.Errorf("custom resource definitions: %w", err)
		}
		files[filepath.Join(manifests, crdFile)] = definitions
		files[filepath.Join(manifests, checksFile)] = list
		files[filepath.Join(registry, plannedFile)] = plannedSource(rows)
		dirs = append(dirs, manifests)
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	for name, data := range files {
		if err := os.WriteFile(name, data, 0o644); err != nil { //nolint:gosec // Published or source files of the repository, world-readable like every other.
			return err
		}
	}
	return nil
}

// readInput reads the source package in dir and joins its version, which
// the package's name selects.
func readInput(dir string) (input, error) {
	files, err := sourceFiles(dir)
	if err != nil {
		return input{}, err
	}
	info, err := parseSources(files)
	if err != nil {
		return input{}, err
	}
	clause, err := parser.ParseFile(token.NewFileSet(), files[0], nil, parser.PackageClauseOnly)
	if err != nil {
		return input{}, err
	}
	var names []string
	for _, v := range versions() {
		if v.name == clause.Name.Name {
			return input{version: v, source: info}, nil
		}
		names = append(names, v.name)
	}
	return input{}, fmt.Errorf("package %s in %s is no configuration version: want %s", clause.Name.Name, dir, strings.Join(names, " or "))
}

// sourceFiles lists the non-test Go files of the package, sorted.
func sourceFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files = append(files, filepath.Join(dir, name))
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, fmt.Errorf("no Go files in %s", dir)
	}
	return files, nil
}

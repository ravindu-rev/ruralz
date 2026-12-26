// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command schemagen generates the authoring and rendered views of the
// ruralz/v1alpha1 JSON Schema from the Go types in pkg/config/v1alpha1, the
// Kubernetes CustomResourceDefinitions of deploy/crds from the rendered
// view, and the served-feature table internal/config/registry/planned_gen.go
// from the types' +ruralz:planned markers, checked against what the release
// serves (internal/milestone). It runs through `go generate` in the types'
// directory and uses only the standard library and this module.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

func main() {
	src := flag.String("src", ".", "directory of the pkg/config/v1alpha1 Go sources")
	out := flag.String("out", "", "output directory for the schema files")
	registry := flag.String("registry", "", "directory of internal/config/registry: the served-feature table "+plannedFile+" is written there")
	manifests := flag.String("crds", "", "output directory for "+crdFile+" and "+checksFile)
	flag.Parse()
	if err := run(*src, *out, *registry, *manifests, milestone.Released()); err != nil {
		fmt.Fprintln(os.Stderr, "schemagen:", err)
		os.Exit(1)
	}
}

// outputs maps each view to its file name.
func outputs() map[view]string {
	return map[view]string{
		authoring: "authoring.schema.json",
		rendered:  "rendered.schema.json",
	}
}

// run writes both schema views into out, the served-feature table into
// registry, and the CustomResourceDefinitions with the list of the checks
// they do not hold into manifests. Every output is computed before the
// first is written, so a marker refused for release leaves the committed
// files as they were.
func run(src, out, registry, manifests string, release milestone.Serving) error {
	switch {
	case out == "":
		return errors.New("-out is required")
	case registry == "":
		return errors.New("-registry is required")
	case manifests == "":
		return errors.New("-crds is required")
	}
	sources, err := sourceFiles(src)
	if err != nil {
		return err
	}
	info, err := parseSources(sources)
	if err != nil {
		return err
	}
	in := input{source: info, resources: resourceTypes(), configs: policyConfigTypes()}
	files := map[string][]byte{}
	for v, name := range outputs() {
		data, err := generate(in, v)
		if err != nil {
			return fmt.Errorf("%s view: %w", v, err)
		}
		files[filepath.Join(out, name)] = data
	}
	definitions, list, err := crds(files[filepath.Join(out, outputs()[rendered])])
	if err != nil {
		return fmt.Errorf("custom resource definitions: %w", err)
	}
	files[filepath.Join(manifests, crdFile)] = definitions
	files[filepath.Join(manifests, checksFile)] = list
	rows, err := plannedTable(in, release)
	if err != nil {
		return fmt.Errorf("served-feature table: %w", err)
	}
	files[filepath.Join(registry, plannedFile)] = plannedSource(rows)
	for _, dir := range []string{out, manifests} {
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

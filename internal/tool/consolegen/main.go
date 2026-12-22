// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command consolegen generates Ruralz Console's TypeScript types and
// operation table from the OpenAPI document of Ruralz Control's REST API
// (api/openapi/ruralz-control-v1.yaml;
// docs/engineering/02-repository-layout-and-conventions.md "Ruralz
// Console toolchain"):
//
//   - a type for every component schema, with the document's descriptions,
//     the values of every named enumeration, the roles each role includes
//     and the bounds of what a request sends;
//   - OperationTypes, the path parameters, query, body and answer of every
//     operation by its name in the operation registry;
//   - operations, each operation's method, path, role, scope and step-up
//     flag, so the Console asks for a code and disables what the user's
//     bindings do not allow by the same table the server enforces.
//
// It runs through `go generate` in its own package directory. A schema
// keyword, a media type or a reference it does not know fails the run with
// its line instead of a wrong type. The package test
// TestGeneratedUpToDate regenerates in memory and compares with the
// committed file, so the Console cannot drift from the API.
package main

//go:generate go run . -out ../../../console/src/api/schema.gen.ts

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ravindu-rev/ruralz/api/openapi"
)

// documentName names the OpenAPI document in errors.
const documentName = "api/openapi/ruralz-control-v1.yaml"

func main() {
	out := flag.String("out", "", "output file (console/src/api/schema.gen.ts)")
	flag.Parse()
	if err := run(context.Background(), *out); err != nil {
		fmt.Fprintln(os.Stderr, "consolegen:", err)
		os.Exit(1)
	}
}

// run writes the TypeScript of the repository's OpenAPI document to out.
func run(ctx context.Context, out string) error {
	if out == "" {
		return errors.New("-out is required")
	}
	data, err := generate(ctx, openapi.Document())
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o750); err != nil {
		return err
	}
	return os.WriteFile(out, data, 0o644) //nolint:gosec // G306: a source file of the repository, world-readable like every other.
}

// generate returns the TypeScript of an OpenAPI document.
func generate(ctx context.Context, document []byte) ([]byte, error) {
	a, err := read(ctx, document)
	if err != nil {
		return nil, err
	}
	return a.render()
}

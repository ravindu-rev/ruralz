// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command ruralz-validate is the GraphQL study's size probe of the CLI
// validating GraphQL documents without planning, the package set the CLI
// would link were supergraph planning errors left to Nodes, reached only
// behind a flag no test passes.
package main

import (
	"context"
	"os"

	"github.com/ravindu-rev/ruralz/internal/cli"
	"github.com/ravindu-rev/ruralz/test/study/graphql/testdata/probe/validate"
)

func main() {
	if len(os.Args) == 4 && os.Args[1] == "-study-graphql-probe" {
		if err := validate.Operation(os.Args[2], os.Args[3]); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(cli.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command ruralz is the GraphQL study's size probe of ruralz: the CLI with the engine packages checking a supergraph would link, reached only
// behind a flag no test passes.
package main

import (
	"context"
	"os"

	"github.com/ravindu-rev/ruralz/internal/cli"
	"github.com/ravindu-rev/ruralz/test/study/graphql/testdata/probe/engine"
)

func main() {
	if len(os.Args) == 5 && os.Args[1] == "-study-graphql-probe" {
		if err := engine.Plan(os.Args[2], os.Args[3], os.Args[4]); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(cli.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

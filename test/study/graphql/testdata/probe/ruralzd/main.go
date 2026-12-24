// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command ruralzd is the GraphQL study's size probe of ruralzd: the Gateway with the engine packages serving GraphQL would link, reached only
// behind a flag no test passes.
package main

import (
	"context"
	"net/http"
	"os"

	"github.com/ravindu-rev/ruralz/internal/gateway"
	"github.com/ravindu-rev/ruralz/test/study/graphql/testdata/probe/engine"
)

func main() {
	if len(os.Args) == 5 && os.Args[1] == "-study-graphql-probe" {
		if err := engine.Serve(context.Background(), http.DefaultClient, os.Args[2], os.Args[3], os.Args[4], os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(gateway.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

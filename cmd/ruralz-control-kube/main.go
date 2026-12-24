// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command ruralz-control-kube is the helper program of the Ruralz Helm
// chart, shipped in the ruralz-control image.
package main

import (
	"context"
	"os"

	"github.com/ravindu-rev/ruralz/internal/chart"
)

func main() {
	os.Exit(chart.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

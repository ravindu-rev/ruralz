// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command ruralz-control runs Ruralz Control (the control plane). It only wires the process to
// package control; logic lives under internal/. The replica handles its own signals: SIGTERM
// and SIGINT stop it, a second one skipping its leadership transfer wait, and SIGHUP reloads
// its process configuration.
package main

import (
	"context"
	"os"

	"github.com/ravindu-rev/ruralz/internal/control"
)

func main() {
	os.Exit(control.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

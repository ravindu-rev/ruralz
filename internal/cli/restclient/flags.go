// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restclient

import "github.com/ravindu-rev/ruralz/internal/cli/command"

// Flags are the flags of a command that calls the REST API: --control,
// --token-file and --ca-file, which come only from the command line
// (docs/reference/01-cli-and-api-surface.md "Global flags").
type Flags struct {
	Config
}

// Bind binds the flags to f.
func (c *Flags) Bind(f *command.Flags) {
	f.String(&c.URL, "control", "URL", "", "The REST API base, such as https://control.example:8090 (required)", command.CompleteNone)
	f.String(&c.TokenFile, "token-file", "PATH", "", "The API token (required)", command.CompleteFile)
	f.String(&c.CAFile, "ca-file", "PATH", "", "Extra trust anchors for the REST API", command.CompleteFile)
}

// Client returns a client of the Ruralz Control the flags name.
func (c *Flags) Client(o Options) (*Client, error) { return New(c.Config, o) }

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restclient

import "github.com/ravindu-rev/ruralz/internal/cli/command"

// Flags are the flags of a command that calls the REST API: --control,
// --token-file and --ca-file, which come only from the command line
// (docs/reference/01-cli-and-api-surface.md "Global flags").
type Flags struct {
	Config

	f     *command.Flags
	names []string
}

// Bind binds the flags to f, for a command that always calls the API.
func (c *Flags) Bind(f *command.Flags) {
	c.bind(f, "The REST API base, such as https://control.example:8090 (required)", "The API token (required)", "Extra trust anchors for the REST API", false)
}

// Use words the flags of a command that calls the API for some of its
// arguments only.
type Use struct {
	// Control completes "The REST API base ", such as "that --env is read
	// from without --environments".
	Control string
	// Note ends the usage of each flag, such as " (with --bundle)".
	Note string
	// SharedCAFile leaves --ca-file out, which other flags of the command
	// bind and whose value the caller sets as CAFile.
	SharedCAFile bool
}

// BindFor binds the flags to f, for a command that calls the API as u says.
func (c *Flags) BindFor(f *command.Flags, u Use) {
	c.bind(f, "The REST API base "+u.Control+u.Note, "The API token of --control"+u.Note, "Extra trust anchors for --control"+u.Note, u.SharedCAFile)
}

// bind binds the flags with their usage texts.
func (c *Flags) bind(f *command.Flags, control, token, ca string, sharedCAFile bool) {
	c.f, c.names = f, []string{"control", "token-file"}
	f.String(&c.URL, "control", "URL", "", control, command.CompleteNone)
	f.String(&c.TokenFile, "token-file", "PATH", "", token, command.CompleteFile)
	if !sharedCAFile {
		c.names = append(c.names, "ca-file")
		f.String(&c.CAFile, "ca-file", "PATH", "", ca, command.CompleteFile)
	}
}

// Unused refuses the flags on a command line that does not call the API;
// serves names what they are for, such as "--env without --environments".
func (c *Flags) Unused(serves string) error {
	for _, name := range c.names {
		if c.f.IsSet(name) {
			return command.Usagef("--%s serves %s", name, serves)
		}
	}
	return nil
}

// Client returns a client of the Ruralz Control the flags name.
func (c *Flags) Client(o Options) (*Client, error) { return New(c.Config, o) }

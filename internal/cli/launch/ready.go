// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"errors"
	"io/fs"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/adminclient"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// Reasons returns the reasons of a /readyz answer on one line: each
// "<reason>[ <code>][: <detail>]", joined by "; ".
func Reasons(r adminclient.Readiness) string {
	if len(r.Reasons) == 0 {
		if r.Status == "" {
			return "no reason given"
		}
		return r.Status
	}
	parts := make([]string, 0, len(r.Reasons))
	for _, rr := range r.Reasons {
		s := printableText(rr.Reason)
		if rr.Code != "" {
			s += " " + printableText(rr.Code)
		}
		if rr.Detail != "" {
			s += ": " + printableText(rr.Detail)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

// CheckHolder reads the holder.json the child writes in its data
// directory on taking the lock and reports whether there was one; a
// version other than the CLI's own exits 2
// (docs/reference/01-cli-and-api-surface.md "Local ruralzd launched by
// the CLI", Binary), and so does a record that does not decode.
func CheckHolder(ws *Workspace, binary string, o Options) (bool, error) {
	h, err := ws.Holder()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, command.NoResultf("%s: read holder.json: %w", binary, err)
	case h.Version != o.version():
		return true, command.NoResultf("%s is version %s, but this ruralz is %s; launch the ruralzd of the same release with --ruralzd PATH",
			binary, printableText(h.Version), o.version())
	default:
		return true, nil
	}
}

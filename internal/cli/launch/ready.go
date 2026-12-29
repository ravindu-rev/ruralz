// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"errors"
	"io/fs"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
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

// RefusedError is the end of a wait for the child's readiness: the child
// refused the Bundle and does not try it again.
type RefusedError struct {
	// Rejection is what the child says of that load.
	Rejection adminapi.Rejection
}

// Error names the code and the message of the load.
func (e *RefusedError) Error() string { return "ruralzd refused the Bundle: " + Cause(e.Rejection) }

// Cause returns the code and the message of a load that the child rejected,
// "<code> <message>", on one printable line.
func Cause(rej adminapi.Rejection) string {
	return command.Printable(strings.TrimSpace(rej.Code + " " + rej.Message))
}

// RejectedBy reports whether rej tells of a load of r: it names its digest, or
// none, as the load failed before it had one.
func (r *Render) RejectedBy(rej adminapi.Rejection) bool {
	return rej.Digest == nil || *rej.Digest == r.TestDigest.String()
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

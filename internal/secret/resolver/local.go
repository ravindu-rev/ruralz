// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package resolver

import (
	"os"

	"github.com/ravindu-rev/ruralz/internal/secret"
)

// FromFile returns the value of u read from the local file at path in place
// of what its reference names, as an entry of ruralz's --secret-overrides
// has it (docs/reference/01-cli-and-api-surface.md "Local ruralzd launched
// by the CLI"): the member that the reference's key names of the JSON object
// the file holds, or without a key the whole file. The value passes the size
// cap and the checks that a resolved one of its use does. The rules of
// RURALZ_SECRET_ROOT and of the file's owner and mode do not apply, since
// the operator names the file and no Bundle does. An error is a fixed reason
// that repeats nothing of the file; the caller names the path.
func FromFile(path string, u secret.Use) (secret.Value, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return secret.Value{}, fileError(err)
	}
	if !fi.Mode().IsRegular() {
		// Never open a FIFO or device: opening can block or act.
		return secret.Value{}, errNotRegular
	}
	f, err := os.OpenFile(path, openFlags, 0) //nolint:gosec // G304: a file the operator names in place of a secret.
	if err != nil {
		return secret.Value{}, fileError(err)
	}
	defer func() { _ = f.Close() }()
	if fi, err = f.Stat(); err != nil {
		return secret.Value{}, errReadFailed
	}
	if !fi.Mode().IsRegular() {
		return secret.Value{}, errNotRegular
	}
	content, err := readLimited(f, fi.Size(), sizeCap(u.Kind))
	if err != nil {
		return secret.Value{}, err
	}
	defer clear(content)
	val, owned, err := valueOf(content, u.Ref.Key)
	if err != nil {
		return secret.Value{}, err
	}
	if owned {
		defer clear(val)
	}
	if err := runCheck(useCheck{kind: u.Kind, check: u.Check}, val); err != nil {
		return secret.Value{}, err
	}
	return secret.NewValue(val), nil
}

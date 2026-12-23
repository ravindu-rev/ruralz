// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// codeOf returns the RZ code an error carries, empty for none.
func codeOf(err error) string {
	if code, ok := errcode.CodeOf(err); ok {
		return code
	}
	return controlstore.CodeOf(err)
}

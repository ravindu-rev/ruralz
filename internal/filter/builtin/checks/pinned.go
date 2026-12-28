// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package checks

import "github.com/ravindu-rev/ruralz/internal/config/hub"

// Pinned returns a new table of the hooks that read content pinned by digest,
// one per field (docs/architecture/02-configuration-model.md "Content pinned
// by digest"), which each binary passes to the pipeline
// (pipeline.Options.Pinned): a file reaches its hook at stage H, an image at
// the online stage and at a Node's activation. The content of a field
// without a hook is read and held against its pin, no more.
func Pinned() hub.PinnedHooks { return hub.PinnedHooks{} }

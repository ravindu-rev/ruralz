// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !ruralz_preview

package milestone

// PreviewBuild reports whether this binary is the preview test build,
// built with the ruralz_preview tag; it is false in every other build, the
// released ones included.
const PreviewBuild = false

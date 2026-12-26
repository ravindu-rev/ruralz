// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build ruralz_preview

package milestone

// PreviewBuild reports whether this binary is the preview test build,
// built with the ruralz_preview tag, as this one is
// (docs/engineering/03-testing-and-quality-strategy.md "Preview builds").
// internal/testkit/binaries sets the tag; release tooling refuses every
// binary built with a tag.
const PreviewBuild = true

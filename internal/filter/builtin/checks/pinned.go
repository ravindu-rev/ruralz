// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package checks

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/graphql"
)

// Pinned returns a new table of the hooks that read content pinned by digest,
// one per field (docs/architecture/02-configuration-model.md "Content pinned
// by digest"), which each binary passes to the pipeline
// (pipeline.Options.Pinned): a file reaches its hook at stage H, an image at
// the online stage and at a Node's activation. The content of a field
// without a hook is read and held against its pin, no more.
//
// The value of the trustedDocuments of validation.graphql is a
// *graphql.Trusted, whose documents stage K checks
// (docs/architecture/07-multi-protocol.md "Depth, complexity and persisted
// queries").
func Pinned() hub.PinnedHooks {
	return hub.PinnedHooks{
		hub.PinnedTrustedDocuments: func(ctx context.Context, data []byte) (any, []hub.PinnedFinding, error) {
			trusted, fs := graphql.ParseTrusted(data)
			return pinnedValue(ctx, trusted, fs)
		},
	}
}

// pinnedValue returns what a hook gives for content that reads as v, or whose
// findings are fs: a finding says its place in the content, since it is
// reported at the field that pins it.
func pinnedValue(ctx context.Context, v any, fs []graphql.Finding) (any, []hub.PinnedFinding, error) {
	if len(fs) == 0 {
		return v, nil, ctx.Err()
	}
	out := make([]hub.PinnedFinding, len(fs))
	for i, f := range fs {
		out[i] = hub.PinnedFinding{Code: f.Code, Message: f.Text(), Hint: f.Hint}
	}
	return nil, out, ctx.Err()
}

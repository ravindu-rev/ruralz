// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package checks

import (
	"context"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/precedence"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/planner"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Pinned returns a new table of the hooks that read content pinned by digest,
// one per field (docs/architecture/02-configuration-model.md "Content pinned
// by digest"), which each binary passes to the pipeline
// (pipeline.Options.Pinned): a file reaches its hook at stage H, an image at
// the online stage and at a Node's activation. The content of a field
// without a hook is read and held against its pin, no more.
//
// Upstream.spec.grpc.descriptors becomes the *transcode.Shared that
// [Descriptors] returns. The value of a graphql.supergraph is a *planner.Graph,
// which stage H holds graphql.subgraphs against, stage K plans documents with
// and a Node serves (docs/architecture/07-multi-protocol.md "Supergraph"). That
// of the trustedDocuments of validation.graphql is a *graphql.Trusted, whose
// documents stage K checks ("Depth, complexity and persisted queries").
func Pinned() hub.PinnedHooks {
	return hub.PinnedHooks{
		hub.PinnedDescriptors: descriptors,
		hub.PinnedSupergraph: func(ctx context.Context, data []byte) (any, []hub.PinnedFinding, error) {
			g, fs := planner.Open(data)
			return pinnedValue(ctx, g, fs)
		},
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

// descriptors is the hook of Upstream.spec.grpc.descriptors: a set that is no
// set, is over a limit, misses an import or does not link gets one
// RZ-CFG-061 (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding
// and reflection").
func descriptors(ctx context.Context, data []byte) (any, []hub.PinnedFinding, error) {
	set, err := descriptor.Parse(ctx, data, descriptor.DefaultLimits())
	if err != nil {
		if e, ok := errors.AsType[*descriptor.Error](err); ok {
			return nil, []hub.PinnedFinding{{Code: descriptor.CodeUnusable, Message: e.Msg, Hint: e.Hint}}, nil
		}
		return nil, nil, err
	}
	return transcode.Share(set), nil, nil
}

// Descriptors returns the descriptor set that c, the grpc.descriptors of an
// Upstream of b, pins, as the hook of [Pinned] read it: one set for every
// Upstream that pins the content, which lives as long as b, and with it the one
// Transcoder of all Routes that transcode by it. It returns false when the
// Upstream pins none, and when the set is not at hand, as that of an image is not
// before the online stage and that of a set with an error is never.
func Descriptors(b *hub.Bundle, c *v1alpha1.PinnedContent) (*transcode.Shared, bool) {
	v, _ := b.PinnedValue(hub.PinnedDescriptors, c)
	set, ok := v.(*transcode.Shared)
	return set, ok
}

// GRPCMethods returns the oracle that tells the protocol fit check of stage I
// which methods the descriptors of an Upstream prove unary (RZ-CFG-064),
// which each binary passes to the pipeline beside [Pinned]
// (pipeline.Options.GRPCMethods).
func GRPCMethods() precedence.MethodOracle {
	return reach.Oracle[*hub.Bundle, *v1alpha1.PinnedContent](func(b *hub.Bundle, c *v1alpha1.PinnedContent) (*descriptor.Set, bool) {
		shared, ok := Descriptors(b, c)
		if !ok {
			return nil, false
		}
		return shared.Set(), true
	})
}

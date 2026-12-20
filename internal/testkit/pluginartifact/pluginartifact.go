// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package pluginartifact pushes Plugin artifacts to a test registry: the
// layout of docs/architecture/05-wasm-plugin-system.md "OCI artifact", an
// OCI image manifest of artifact type application/vnd.ruralz.plugin.v1
// over the ArtifactConfig config with one application/wasm layer,
// optionally signed as ruralz plugin push signs it. Tests only.
package pluginartifact

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
)

// Options shape one pushed artifact; the zero Options push the Plugin
// layout unsigned.
type Options struct {
	// Sign signs the manifest with the key; nil leaves it unsigned.
	Sign *signingtest.Key
	// ArtifactType, ConfigMediaType and LayerMediaType replace the
	// layout's, for a test of another layout.
	ArtifactType, ConfigMediaType, LayerMediaType string
	// LayerSize replaces the layer descriptor's size, for a test of a
	// binary past the limit; 0 keeps the binary's.
	LayerSize int64
}

// Push pushes bin as a Plugin artifact to repo and returns the manifest's
// descriptor.
func Push(ctx context.Context, tb testing.TB, repo *signing.Repository, bin []byte, o Options) signing.Descriptor {
	tb.Helper()
	pick := func(v, def string) string {
		if v != "" {
			return v
		}
		return def
	}
	cfg, err := repo.PushBlob(ctx, pick(o.ConfigMediaType, hub.MediaTypePluginConfig),
		[]byte(`{"abi":"ruralz.plugin.v1","phases":["onRequestHeaders"],"capabilities":[],"pdkVersion":"test"}`))
	if err != nil {
		tb.Fatal(err)
	}
	layer, err := repo.PushBlob(ctx, pick(o.LayerMediaType, hub.MediaTypeWasm), bin)
	if err != nil {
		tb.Fatal(err)
	}
	size := layer.Size
	if o.LayerSize != 0 {
		size = o.LayerSize
	}
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": signing.MediaTypeImageManifest, "artifactType": pick(o.ArtifactType, hub.ArtifactTypePlugin),
		"config": map[string]any{"mediaType": cfg.MediaType, "digest": cfg.Digest.String(), "size": cfg.Size},
		"layers": []any{map[string]any{"mediaType": layer.MediaType, "digest": layer.Digest.String(), "size": size}},
	})
	if err != nil {
		tb.Fatal(err)
	}
	md, err := repo.PushManifest(ctx, signing.MediaTypeImageManifest, raw, "")
	if err != nil {
		tb.Fatal(err)
	}
	if o.Sign != nil {
		st, err := signing.SignatureStatement(md.Digest, nil)
		if err != nil {
			tb.Fatal(err)
		}
		created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		if _, err := signing.PushSignature(ctx, repo, md, o.Sign.Sign(tb, st, nil), created); err != nil {
			tb.Fatal(err)
		}
	}
	return md
}

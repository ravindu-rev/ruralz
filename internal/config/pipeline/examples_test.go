// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
)

// examplesDir is the repository's examples/ directory, read in place: the
// golden corpus of test/conformance/config holds the outputs, so this
// package keeps no copy of an example Bundle or of its outputs
// (docs/engineering/03-testing-and-quality-strategy.md "Golden tests").
const examplesDir = "../../../examples"

// TestExampleBundlesRunEveryStage runs every example Bundle through every
// stage, without --env and for each Environment of the control/ beside it: no
// diagnostic, warnings included, a Revision, the same digest for one and
// many workers, and canonical re-entry of the Revision, with the files that
// it pins, to the same digest. The Bundle of a divided Quota has a variable
// without a default, so it has no render without --env.
func TestExampleBundlesRunEveryStage(t *testing.T) {
	shop := []string{"", "staging", "prod"}
	for _, x := range []struct {
		name         string
		environments []string
	}{
		{"shop-bundle", shop},
		{"shop-rest-bundle", shop},
		{"mcp-gateway-bundle", shop},
		{"mcp-server-bundle", shop},
		{"a2a-bundle", shop},
		{"model-comparison-bundle", shop},
		{"transcoding-bundle", shop},
		{"graphql-bundle", shop},
		{"events-bundle", shop},
		{"multi-region/divided-quota-bundle", []string{"prod-eu", "prod-us"}},
	} {
		name, dir := x.name, filepath.Join(examplesDir, filepath.FromSlash(x.name))
		envs := loader.Source{Path: filepath.Join(filepath.Dir(dir), "control", "environments.yaml")}
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("example %s: %v", name, err)
		}
		for _, env := range x.environments {
			t.Run(name+"/"+env, func(t *testing.T) {
				req := Request{Source: loader.Source{Path: dir}, Environment: env}
				if env != "" {
					req.Environments = envs
				}
				var digests []string
				for _, workers := range []int{1, 4} {
					p := newPipeline(t, Options{Workers: workers})
					res, err := p.Run(t.Context(), req)
					if err != nil {
						t.Fatalf("Run: %v", err)
					}
					wantClean(t, "run", res.Diagnostics)
					if res.Validated == nil {
						t.Fatal("no Validated for a clean run")
					}
					digests = append(digests, res.Validated.Revision.Digest.String())
					back, err := p.FromCanonical(t.Context(), CanonicalRequest{
						Content: res.Validated.Revision.Content, Digest: res.Validated.Revision.Digest, Name: "lkg.json",
						Pinned: pinned.NewContents(res.Validated.PinnedFiles, ""),
					})
					if err != nil {
						t.Fatalf("FromCanonical: %v", err)
					}
					wantClean(t, "canonical re-entry", back.Diagnostics)
					if back.Validated == nil || back.Validated.Revision.Digest != res.Validated.Revision.Digest {
						t.Errorf("canonical re-entry: Validated %v, want digest %s", back.Validated, res.Validated.Revision.Digest)
					}
				}
				if digests[0] != digests[1] {
					t.Errorf("digest with 1 worker %s, with 4 workers %s", digests[0], digests[1])
				}
			})
		}
	}
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/render"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// convertSource rewrites every file of the Bundle at src under target, as
// ruralz bundle render --api-version does.
func convertSource(t *testing.T, p *Pipeline, src loader.Source, target string) fstest.MapFS {
	t.Helper()
	b, err := p.Parse(t.Context(), src)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	var sources []render.SourceFile
	for _, f := range b.Files() {
		rs, ds, err := b.ParseFile(t.Context(), f.Path)
		if err != nil || len(ds) > 0 {
			t.Fatalf("ParseFile(%s) = %q, %v", f.Path, texts(ds), err)
		}
		sf := render.SourceFile{Path: f.Path}
		for _, r := range rs {
			sf.Documents = append(sf.Documents, r.Root)
		}
		sources = append(sources, sf)
	}
	out, ds, err := render.Convert(t.Context(), sources, target, p.Converters())
	if err != nil || len(ds) > 0 {
		t.Fatalf("Convert = %q, %v", texts(ds), err)
	}
	converted := fstest.MapFS{}
	for _, f := range out {
		converted[f.Path] = &fstest.MapFile{Data: f.Content}
	}
	return converted
}

// TestConversionThroughFacade covers what ruralz bundle render
// --api-version runs through the facade: the Bundle's files parsed under
// the run's limits (Parse), converted with the shared registry
// (Converters), and both trees built for every Environment of the
// environments file in file order (ReadEnvironments, BuildFunc), which
// yield equal Revisions; a tree that does not build yields no digest and
// its diagnostics.
func TestConversionThroughFacade(t *testing.T) {
	p := newPipeline(t, Options{})
	files := validBundle()
	files["overlays/prod/r.yaml"] = "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: a\nspec:\n  timeout: 4s\n"
	files["upstreams.yaml"] = docs(upstreamDoc("orders")+"  timeout: ${TIMEOUT:-2s}\n", upstreamDoc("secure"))
	src := loader.Source{FS: bundle(files), Path: "."}
	control := loader.Source{FS: fstest.MapFS{"envs.yaml": {Data: []byte(docs(
		environmentDoc("staging", "\n  variables:\n    TIMEOUT: 3s"),
		environmentDoc("prod", " {}"),
	))}}, Path: "envs.yaml"}

	envs, err := p.ReadEnvironments(t.Context(), control)
	if err != nil {
		t.Fatalf("ReadEnvironments: %v", err)
	}
	if got := envs.FileOrder(); !slices.Equal(got, []string{"staging", "prod"}) {
		t.Fatalf("FileOrder = %q", got)
	}
	converted := convertSource(t, p, src, v1alpha1.APIVersion)
	cs, err := render.VerifyConversion(t.Context(), envs.FileOrder(), p.BuildFunc(src, control), p.BuildFunc(loader.Source{FS: converted, Path: "."}, control))
	if err != nil {
		t.Fatalf("VerifyConversion: %v", err)
	}
	if !render.AllEqual(cs) || cs[0].Source.Digest == cs[1].Source.Digest {
		t.Errorf("comparisons %+v, want equal Revisions per Environment, different between Environments", cs)
	}

	broken := p.BuildFunc(loader.Source{FS: bundle(map[string]string{"ruralz.yaml": gatewayDoc, "r.yaml": routeDoc("a", "x", "")}), Path: "."}, control)
	digest, ds, err := broken(t.Context(), "prod")
	if err != nil || !digest.IsZero() || !ds.HasErrors() {
		t.Errorf("BuildFunc of a failing Bundle = %s, %q, %v; want no digest and its diagnostics", digest, texts(ds), err)
	}
	if _, _, err := p.BuildFunc(loader.Source{FS: converted, Path: "missing"}, control)(t.Context(), "prod"); !errors.Is(err, loader.ErrSource) {
		t.Errorf("BuildFunc of a missing source: %v, want loader.ErrSource", err)
	}
}

// TestConversionBothWays migrates a Bundle to ruralz/v1beta1 and back: one
// with an overlay, a $patch entry, ${VAR} expressions, a JSON file and pinned
// files, whose sources mix the versions. Every document of a tree names the
// target, no pinned file is copied, and each tree builds, with the pinned
// files of the source, the Revision of the source for every Environment; the
// way back ends at the tree it began with.
func TestConversionBothWays(t *testing.T) {
	p := newPipelineOf(t, milestone.Preview())
	files := pinningBundle()
	files["ruralz.yaml"] = docs(gatewayDoc, beta(upstreamDoc("orders")+"  timeout: ${TIMEOUT:-2s}\n"), upstreamDoc("spare"))
	files["routes.json"] = `{"apiVersion": "ruralz/v1beta1", "kind": "Route", "metadata": {"name": "a", "labels": {"template": "$${id}"}},
 "spec": {"match": {"path": {"prefix": "/a"}}, "upstreams": [{"name": "orders"}, {"name": "spare", "weight": 0}], "timeout": "${ROUTE_TIMEOUT:-5s}"}}` + "\n"
	files["overlays/prod/a.yaml"] = beta("apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: a\nspec:\n  upstreams:\n    - name: spare\n      $patch: delete\n")
	files["overlays/prod/cart.yaml"] = "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata:\n  name: cart\nspec:\n  grpc:\n    descriptors: " + filePin("pb/cart.v2.pb", "another "+apiPB) + "\n"
	files["pb/cart.v2.pb"] = "another " + apiPB
	control := loader.Source{FS: fstest.MapFS{"envs.yaml": {Data: []byte(docs(
		environmentDoc("staging", "\n  variables:\n    TIMEOUT: 3s"),
		beta(environmentDoc("prod", " {}")),
	))}}, Path: "envs.yaml"}
	source := loader.Source{FS: bundle(files), Path: "."}
	src := source
	var older fstest.MapFS
	for _, target := range []string{v1alpha1.APIVersion, v1beta1.APIVersion, v1alpha1.APIVersion} {
		tree := convertSource(t, p, src, target)
		for path, f := range tree {
			docs := strings.Count(files[path], "metadata")
			if docs == 0 || strings.Count(string(f.Data), target) != docs {
				t.Errorf("%s holds a document of another version, or is no configuration file:\n%s", path, f.Data)
			}
		}
		if got := string(tree["overlays/prod/a.yaml"].Data); !strings.Contains(got, `"$patch": delete`) {
			t.Errorf("the overlay lost its $patch:\n%s", got)
		}
		if got := string(tree["routes.json"].Data); !strings.Contains(got, `"${ROUTE_TIMEOUT:-5s}"`) || !strings.Contains(got, `"$${id}"`) {
			t.Errorf("the Route lost an expression:\n%s", got)
		}
		src = loader.Source{FS: tree, Path: ".", Pinned: loader.NewPinnedFiles(source)}
		cs, err := render.VerifyConversion(t.Context(), []string{"staging", "prod"}, p.BuildFunc(source, control), p.BuildFunc(src, control))
		if err != nil {
			t.Fatalf("VerifyConversion: %v", err)
		}
		if !render.AllEqual(cs) || cs[0].Source.Digest == cs[1].Source.Digest {
			t.Errorf("converted to %s: comparisons %+v, want equal Revisions per Environment, different between Environments", target, cs)
		}
		if target != v1alpha1.APIVersion {
			continue
		}
		if older == nil {
			older = tree
		}
		for path := range tree {
			if !bytes.Equal(tree[path].Data, older[path].Data) {
				t.Errorf("%s changed on the way to ruralz/v1beta1 and back:\n%s\nwant\n%s", path, tree[path].Data, older[path].Data)
			}
		}
	}
}

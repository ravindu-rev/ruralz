// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// imagesFake serves the content of pinned images by reference, or an error,
// and records what it fetched.
type imagesFake struct {
	mu       sync.Mutex
	contents map[string]string
	errs     map[string]error
	fetched  []string
	// before, when set, runs in each Fetch.
	before func()
}

func (f *imagesFake) Fetch(ctx context.Context, image string, limit int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetched = append(f.fetched, image)
	if f.before != nil {
		f.before()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if n := len(f.contents[image]); int64(n) > limit {
		return nil, errcode.Errorf(hub.CodePinnedLimit, "the layer holds %d bytes", n)
	}
	return []byte(f.contents[image]), f.errs[image]
}

// calls returns what was fetched, sorted.
func (f *imagesFake) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(slices.Values(f.fetched))
}

// pinnedHooks reads every field to the field's name and the content; content
// that starts with "bad" breaks the rules of its field.
func pinnedHooks() hub.PinnedHooks {
	out := hub.PinnedHooks{}
	for _, f := range hub.PinnedFields() {
		out[f] = func(ctx context.Context, data []byte) (any, []hub.PinnedFinding, error) {
			if strings.HasPrefix(string(data), "bad") {
				return nil, []hub.PinnedFinding{{Code: "RZ-CFG-062", Message: "no Query type"}}, ctx.Err()
			}
			return f.String() + "=" + string(data), nil, ctx.Err()
		}
	}
	return out
}

// pinningHarness is a harness that serves the milestone in progress, whose
// fields pin content, with the policy artifacts of arts, and the Factory of
// its authz.opa Policies.
func pinningHarness(t *testing.T, arts hub.PolicyArtifacts, images hub.PinnedImages, edit ...func(*pipeline.Options)) (*harness, *pipeline.Pipeline, *fakeFactory) {
	t.Helper()
	tc, err := sharedToolchain()
	if err != nil {
		t.Fatal(err)
	}
	engines := hub.Engines{v1alpha1.PolicyTypeAuthzOPA: engineFake{}}
	o := pipeline.Options{
		Checks: hub.Checks{}, ConfigSchemas: checks.ConfigSchemas(), Engines: engines, CEL: tc.cel, Workers: 1,
		Schemas: tc.pipe.Schemas(), Registry: registry.NewFor(m3()), Pinned: pinnedHooks(),
	}
	for _, fn := range edit {
		fn(&o)
	}
	p, err := pipeline.New(o)
	if err != nil {
		t.Fatal(err)
	}
	opa := &fakeFactory{typ: v1alpha1.PolicyTypeAuthzOPA, behave: map[string]behavior{}}
	h := newHarness(t, func(d *Deps) {
		d.Pipeline, d.Engines, d.PolicyArtifacts, d.PinnedImages = p, engines, arts, images
		d.Filters = filter.NewRegistry(map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeAuthzOPA: opa})
	})
	return h, p, opa
}

// pinnedDigest returns the digest of a pinned file that holds content.
func pinnedDigest(content string) string { return revision.Sum([]byte(content)).String() }

// grpcDoc returns the grpc Upstream name whose descriptors pin pins.
func grpcDoc(name, pin string) string {
	return doc("Upstream", name, "  protocol: grpc\n  endpoints:\n    - address: \"127.0.0.1:9100\"\n  grpc:\n    descriptors: "+pin+"\n")
}

// runPinning runs p on the documents docs and the pinned files beside them.
func runPinning(t *testing.T, p *pipeline.Pipeline, files map[string]string, docs ...string) *pipeline.Result {
	t.Helper()
	fs := fstest.MapFS{"ruralz.yaml": {Data: []byte(strings.Join(docs, "---\n"))}}
	for name, content := range files {
		fs[name] = &fstest.MapFile{Data: []byte(content)}
	}
	res, err := p.Run(t.Context(), pipeline.Request{Source: loader.Source{FS: fs, Path: "."}})
	if err != nil || res.Validated == nil {
		t.Fatalf("pipeline: %v %s", err, text(res.Diagnostics))
	}
	return res
}

// TestPinnedContentOfSnapshot covers what an activation makes of the content
// a Revision pins: each image fetched once, however many resources pin it and
// whether or not a Route reaches one, its value beside those of the files in
// the Bundle that the snapshot and its Filters hold, no bytes of a file in
// the snapshot, and an Input that stays as it was for the next attempt. What
// the cache keeps after the activation names every pin, an image by its
// reference and a file by its digest, beside the policy artifacts.
func TestPinnedContentOfSnapshot(t *testing.T) {
	image, docs := pinnedRef("cart", "a"), pinnedRef("docs", "b")
	arts := &artifactsFake{layers: map[string]string{pinnedRef("opa", "c"): "opa"}}
	images := &imagesFake{contents: map[string]string{image: "cart api", docs: "documents"}}
	h, p, opa := pinningHarness(t, arts, images)
	res := runPinning(t, p, map[string]string{"pb/shop.pb": "shop api"},
		gateway(attach("opa")), upstreamDoc("orders", "127.0.0.1:9000", ""), routeDoc("orders", "/orders", "orders", ""),
		grpcDoc("cart", `{image: "`+image+`"}`), grpcDoc("cart-2", `{image: "`+image+`"}`),
		grpcDoc("shop", `{file: "pb/shop.pb", digest: "`+pinnedDigest("shop api")+`"}`),
		policyDoc("trusted", "validation.graphql", `{"trustedDocuments":{"image":"`+docs+`"}}`, ""),
		policyDoc("opa", "authz.opa", `{"query":"data.a.allow","bundle":"`+pinnedRef("opa", "c")+`"}`, ""),
	)
	for range 2 {
		c := h.mustCompile(res, nil)
		if got, want := images.calls(), []string{image, docs}; !slices.Equal(got, want) {
			t.Errorf("fetched %v, want %v", got, want)
		}
		images.fetched = nil
		want := map[string]string{"cart": "cart api", "cart-2": "cart api", "shop": "shop api", "trusted": "documents"}
		for _, pin := range c.Snapshot.Validated.Bundle.Pins() {
			name := pin.Resource.Name
			got, ok := c.Snapshot.Validated.Bundle.PinnedValue(pin.Field, pin.Content)
			if !ok || got != pin.Field.String()+"="+want[name] {
				t.Errorf("%s: value %v, %t in the snapshot; want that of %q", name, got, ok, want[name])
			}
			_, before := res.Validated.Bundle.PinnedValue(pin.Field, pin.Content)
			if before != (pin.Image() == "") {
				t.Errorf("%s: value %t in the Bundle of the Input after the compile", name, before)
			}
		}
		if n := len(c.Snapshot.Validated.PinnedFiles); n != 0 {
			t.Errorf("the snapshot holds the bytes of %d pinned files", n)
		}
		if fs := res.Validated.PinnedFiles; len(fs) != 1 || string(fs[0].Data) != "shop api" {
			t.Errorf("the Input holds the pinned files %v after the compile", fs)
		}
		if envs := opa.envsOf("opa"); envs[len(envs)-1].Bundle != c.Snapshot.Validated.Bundle {
			t.Error("the Filter was built with another Bundle than the snapshot holds")
		}
		c.Activate()
	}
	want := []string{pinnedRef("opa", "c"), image, docs, pinnedDigest("shop api")}
	if len(arts.retained) != 2 || !slices.Equal(arts.retained[0], want) {
		t.Errorf("retained %v, want %v after each activation", arts.retained, want)
	}
}

// TestPinnedImageFailures covers the refusals of step 1: a registry that does
// not answer for a pinned image is RZ-CFG-063 with ErrPinnedUnavailable, so
// the activation asks again, alone and beside a policy artifact whose
// registry did not answer either; a deterministic failure of one of them, or
// content that breaks the rules of its field, is not retried. The findings of
// images and policy artifacts come together, sorted, each at the field that
// names it, and nothing behind step 1 runs.
func TestPinnedImageFailures(t *testing.T) {
	good, down, unsigned, other, bad := pinnedRef("good", "a"), pinnedRef("down", "b"), pinnedRef("unsigned", "c"), pinnedRef("other", "d"), pinnedRef("bad", "e")
	opa, opaDown, opaUnsigned := pinnedRef("opa", "1"), pinnedRef("opa-down", "2"), pinnedRef("opa-unsigned", "3")
	noAnswer := errors.New("connection refused")
	arts := &artifactsFake{
		layers: map[string]string{opa: "opa"},
		errs:   map[string]error{opaDown: noAnswer, opaUnsigned: errcode.Wrap(hub.CodeEngineArtifact, errcode.Errorf(hub.CodePluginSignature, "no valid signature"))},
	}
	images := &imagesFake{
		contents: map[string]string{good: "api", bad: "bad api"},
		errs: map[string]error{
			down: noAnswer, unsigned: errcode.Wrap(hub.CodePinnedContent, errcode.Errorf(hub.CodePluginSignature, "no valid signature")),
			other: errcode.Wrap(hub.CodePinnedDigest, errors.New("other bytes")),
		},
	}
	h, p, _ := pinningHarness(t, arts, images)
	run := func(t *testing.T, image, bundle string) *pipeline.Result {
		t.Helper()
		return runPinning(t, p, nil, gateway(attach("opa")), upstreamDoc("orders", "127.0.0.1:9000", ""), routeDoc("orders", "/orders", "orders", ""),
			grpcDoc("cart", `{image: "`+image+`"}`), policyDoc("opa", "authz.opa", `{"query":"data.a.allow","bundle":"`+bundle+`"}`, ""))
	}
	const (
		atImage  = " error RZ-CFG-063 Upstream/cart spec.grpc.descriptors: image "
		atBundle = " error RZ-CFG-054 Policy/opa spec.config.bundle: policy artifact "
	)
	for _, tt := range []struct {
		name          string
		image, bundle string
		want          []string
		err           error
	}{
		{"a registry that does not answer", down, opa, []string{atImage + down + " is unavailable: connection refused"}, ErrPinnedUnavailable},
		{"no answer for either", down, opaDown, []string{atImage + down, atBundle + opaDown + " is unavailable"}, ErrTransient},
		{"no answer beside a refused policy artifact", down, opaUnsigned, []string{atImage + down, atBundle + opaUnsigned}, nil},
		{"a refused image beside no answer", unsigned, opaDown, []string{atImage + unsigned + ": RZ-CFG-033: no valid signature", atBundle + opaDown}, nil},
		{"an image without a valid signature", unsigned, opa, []string{atImage + unsigned + ": RZ-CFG-033: no valid signature"}, nil},
		{"an image of other bytes", other, opa, []string{" error RZ-CFG-027 Upstream/cart spec.grpc.descriptors: image " + other + ": other bytes"}, nil},
		{"content that breaks the rules of its field", bad, opa, []string{" error RZ-CFG-062 Upstream/cart spec.grpc.descriptors: no Query type"}, nil},
		{"a policy artifact alone", good, opaDown, []string{atBundle + opaDown + " is unavailable"}, ErrArtifactsUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, ds, err := h.compile(run(t, tt.image, tt.bundle), nil)
			if c != nil || len(ds) != len(tt.want) {
				t.Fatalf("Compile = %v, %v\n%s", c, err, text(ds))
			}
			for i, got := range lines(ds) {
				if !strings.Contains(got, tt.want[i]) {
					t.Errorf("finding %d: %s, want %s", i, got, tt.want[i])
				}
				if ds[i].SignatureFailed != strings.Contains(got, "no valid signature") {
					t.Errorf("finding %d: %s, says a signature failed: %v", i, got, ds[i].SignatureFailed)
				}
			}
			if (tt.err == nil && err != nil) || !errors.Is(err, tt.err) || errors.Is(err, ErrTransient) != (tt.err != nil) {
				t.Errorf("err = %v, want %v", err, tt.err)
			}
		})
	}
	if n := h.stores.calls(); n != 0 {
		t.Errorf("Acquire ran %d times after step 1 refused", n)
	}

	noRegistry, p, _ := pinningHarness(t, arts, nil)
	_, ds, err := noRegistry.compile(runPinning(t, p, nil, gateway(""), grpcDoc("cart", `{image: "`+good+`"}`)), nil)
	if err != nil || len(ds) != 1 || !strings.Contains(text(ds), atImage+good+" cannot be fetched: this run has no registry access") {
		t.Errorf("without registry access: %v, %s", err, text(ds))
	}
}

// TestPinnedImageLimit covers the source limit of a Node, which the canonical
// bytes, the pinned files and the pinned images of a Revision share: the image
// that passes it refuses the Revision for good with RZ-CFG-001.
func TestPinnedImageLimit(t *testing.T) {
	one, two := pinnedRef("one", "a"), pinnedRef("two", "b")
	images := &imagesFake{contents: map[string]string{one: strings.Repeat("1", 3000), two: strings.Repeat("2", 3000)}}
	file := strings.Repeat("f", 3000)
	docs := []string{
		gateway(""), grpcDoc("one", `{image: "`+one+`"}`), grpcDoc("two", `{image: "`+two+`"}`),
		grpcDoc("shop", `{file: "shop.pb", digest: "`+pinnedDigest(file)+`"}`),
	}
	files := map[string]string{"shop.pb": file}
	_, p, _ := pinningHarness(t, nil, images)
	size := int64(len(runPinning(t, p, files, docs...).Validated.Revision.Content)) + 9000
	for _, tt := range []struct {
		name  string
		limit int64
		want  string
	}{
		{name: "at the limit", limit: size},
		{name: "one byte past it", limit: size - 1, want: "error RZ-CFG-001 Upstream/two spec.grpc.descriptors: image " + two + " takes the content of the Revision past the limit of"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, p, _ := pinningHarness(t, nil, images, func(o *pipeline.Options) { o.Limits.MaxSourceBytes = tt.limit })
			res := runPinning(t, p, files, docs...)
			if tt.want == "" {
				h.mustCompile(res, nil).Discard()
				return
			}
			c, ds, err := h.compile(res, nil)
			if c != nil || err != nil || len(ds) != 1 || !strings.Contains(text(ds), tt.want) {
				t.Errorf("Compile = %v, %v, %s; want %s and no other try", c, err, text(ds), tt.want)
			}
		})
	}
}

// TestPinnedImageDeadline covers the compile deadline and Stop: a fetch they
// end is ctx's error, no finding.
func TestPinnedImageDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	images := &imagesFake{contents: map[string]string{pinnedRef("a", "a"): "api"}, before: cancel}
	h, p, _ := pinningHarness(t, nil, images)
	res := runPinning(t, p, nil, gateway(""), grpcDoc("cart", `{image: "`+pinnedRef("a", "a")+`"}`))
	c, ds, err := h.comp.Compile(ctx, Input{Validated: res.Validated, Files: res.Files})
	if c != nil || len(ds) != 0 || !errors.Is(err, context.Canceled) {
		t.Errorf("Compile = %v, %s, %v; want context.Canceled", c, text(ds), err)
	}
}

// TestPinnedServeCheck covers a Revision that pins content and has what the
// build does not serve: the serve check refuses it before any fetch.
func TestPinnedServeCheck(t *testing.T) {
	images := &imagesFake{}
	h := newHarnessOf(t, m3Toolchain, func(d *Deps) { d.PinnedImages = images })
	res := h.validate(gateway(""), grpcDoc("cart", `{image: "`+pinnedRef("a", "a")+`"}`),
		doc("Upstream", "events", "  protocol: kafka\n  endpoints:\n    - address: \"127.0.0.1:9092\"\n  messaging:\n    topic: orders\n"))
	for _, got := range h.rejects(res) {
		if !strings.Contains(got, "RZ-CFG-040") {
			t.Errorf("finding %s, want RZ-CFG-040", got)
		}
	}
	if got := images.calls(); len(got) != 0 {
		t.Errorf("fetched %v after the serve check refused", got)
	}
}

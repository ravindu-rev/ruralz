// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// TestOnlineStage covers the online stage: it follows the digest, which it
// never changes; without registry access it fails each Plugin with
// RZ-CFG-028 at its spec.image, naming it, while a Bundle without Plugins
// passes; a run with an offline error never reaches it.
func TestOnlineStage(t *testing.T) {
	p := newPipeline(t, Options{})
	shop := loader.Source{Path: filepath.Join(examplesDir, "shop-bundle")}
	offline, err := p.Run(t.Context(), Request{Source: shop})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	online, err := p.Run(t.Context(), Request{Source: shop, Online: true})
	if err != nil {
		t.Fatalf("Run(Online): %v", err)
	}
	wantTexts(t, "online", online.Diagnostics,
		`plugins/geo-block.yaml:6:10 error RZ-CFG-028 Plugin/geo-block spec.image: Plugin "geo-block" cannot be fetched: this run has no registry access`)
	if online.Validated == nil || online.Validated.Revision.Digest != offline.Validated.Revision.Digest {
		t.Error("the online stage changed the digest or dropped the Revision")
	}
	rest, err := p.Run(t.Context(), Request{Source: loader.Source{Path: filepath.Join(examplesDir, "shop-rest-bundle")}, Online: true})
	if err != nil {
		t.Fatalf("Run(shop-rest-bundle): %v", err)
	}
	wantClean(t, "a Bundle without Plugins", rest.Diagnostics)
	failing := run(t, p, bundle(map[string]string{
		"ruralz.yaml": gatewayDoc,
		"r.yaml":      routeDoc("a", "nowhere", ""),
	}), Request{Online: true})
	if len(withCode(failing.Diagnostics, CodeArtifact)) != 0 || failing.Validated != nil {
		t.Errorf("a failing run reached the online stage: %q", texts(failing.Diagnostics))
	}
	if ds, err := p.Online(t.Context(), nil); ds != nil || err != nil {
		t.Errorf("Online(nil) = %q, %v", texts(ds), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.Online(ctx, online.Validated); !errors.Is(err, context.Canceled) {
		t.Errorf("Online(canceled) = %v, want context.Canceled", err)
	}
}

// fakePluginArtifacts serves binaries by image, or fails with errs.
type fakePluginArtifacts struct {
	bins map[string][]byte
	errs map[string]error
}

func (f fakePluginArtifacts) Fetch(_ context.Context, image string) ([]byte, error) {
	if err, ok := f.errs[image]; ok {
		return nil, err
	}
	return f.bins[image], nil
}

// fakePluginChecker records what it checks and answers findings.
type fakePluginChecker struct {
	got      []hub.PluginCheck
	findings []hub.PluginFinding
}

func (f *fakePluginChecker) Check(_ context.Context, plugins []hub.PluginCheck) ([]hub.PluginFinding, error) {
	f.got = plugins
	return f.findings, nil
}

// TestOnlinePlugins: every Plugin is fetched by its image, a fetch failure
// keeping its code at spec.image (RZ-CFG-028 when it has none); the
// fetched ones go to the checker with the configs of the plugin Policies
// some chain runs, and its findings land on the Plugin or on the Policy, a
// warning among them refusing nothing.
func TestOnlinePlugins(t *testing.T) {
	const image = "ghcr.io/acme/ruralz-plugins/geo-block:1.4.0@sha256:fc37c2971bb6e82aa12a871aed718818afcf45ab42bd093f0cf52f4ad8045435"
	shop := loader.Source{Path: filepath.Join(examplesDir, "shop-bundle")}
	checker := &fakePluginChecker{findings: []hub.PluginFinding{
		{Plugin: "geo-block", Code: "RZ-CFG-050", Path: diag.Path{diag.Field("spec"), diag.Field("capabilities")}, Message: "too much"},
		{Plugin: "geo-block", Policy: "geo-block-default", Code: "RZ-CFG-051", Path: diag.Path{diag.Field("spec"), diag.Field("config")}, Message: "refused"},
	}}
	p := newPipeline(t, Options{PluginArtifacts: fakePluginArtifacts{bins: map[string][]byte{image: []byte("wasm")}}, Plugins: checker})
	res, err := p.Run(t.Context(), Request{Source: shop, Online: true})
	if err != nil {
		t.Fatal(err)
	}
	wantTexts(t, "checked", res.Diagnostics,
		`plugins/geo-block.yaml:9:17 error RZ-CFG-050 Plugin/geo-block spec.capabilities: too much`,
		`plugins/geo-block.yaml:30:5 error RZ-CFG-051 Policy/geo-block-default spec.config: refused`)
	if len(checker.got) != 1 || checker.got[0].Name != "geo-block" || string(checker.got[0].Binary) != "wasm" ||
		len(checker.got[0].Configs) != 1 || checker.got[0].Configs[0].Policy != "geo-block-default" {
		t.Errorf("checked %+v", checker.got)
	}
	checker = &fakePluginChecker{findings: []hub.PluginFinding{
		{Plugin: "geo-block", Code: "RZ-CFG-028", Severity: diag.SeverityWarning, Path: diag.Path{diag.Field("spec"), diag.Field("image")}, Message: "may fail"},
	}}
	p = newPipeline(t, Options{PluginArtifacts: fakePluginArtifacts{bins: map[string][]byte{image: []byte("wasm")}}, Plugins: checker})
	if res, err = p.Run(t.Context(), Request{Source: shop, Online: true}); err != nil {
		t.Fatal(err)
	}
	wantTexts(t, "a warning of the checker", res.Diagnostics,
		`plugins/geo-block.yaml:6:10 warning RZ-CFG-028 Plugin/geo-block spec.image: may fail`)
	if res.HasErrors() {
		t.Error("a warning of the checker refuses the Bundle")
	}
	for name, tt := range map[string]struct {
		err  error
		want string
	}{
		"a coded failure":   {errcode.Wrap("RZ-CFG-033", errors.New("unsigned")), "RZ-CFG-033"},
		"a registry outage": {errors.New("connection refused"), "RZ-CFG-028"},
	} {
		checker := &fakePluginChecker{}
		p := newPipeline(t, Options{PluginArtifacts: fakePluginArtifacts{errs: map[string]error{image: tt.err}}, Plugins: checker})
		res, err := p.Run(t.Context(), Request{Source: shop, Online: true})
		if err != nil {
			t.Fatal(err)
		}
		if ds := withCode(res.Diagnostics, tt.want); len(ds) != 1 || ds[0].Path.String() != "spec.image" || checker.got != nil {
			t.Errorf("%s: %q, checked %+v", name, texts(res.Diagnostics), checker.got)
		}
	}
}

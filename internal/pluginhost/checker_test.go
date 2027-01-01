// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// checkPlugin returns a PluginCheck of bin with spec, under an image
// pinned to bin's digest.
func checkPlugin(name string, bin []byte, spec *v1alpha1.PluginSpec, configs ...hub.PluginConfigCheck) hub.PluginCheck {
	spec.Image = "registry.example/" + name + "@" + revision.Sum(bin).String()
	return hub.PluginCheck{Name: name, Spec: spec, Binary: bin, Configs: configs}
}

// configuringGuest returns a guest in onRequestHeaders whose rz_configure
// returns result.
func configuringGuest(result int32) []byte {
	g := ht.NewGuest()
	g.Configure(ht.I32Const(result))
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	return g.Encode()
}

// TestChecker covers the online stage's Plugin check: an accepted Plugin
// has no finding; a Plugin.spec disagreement, a Capability excess and a
// binary that does not read are the Plugin's, at its spec; a config
// rz_configure refuses is the Policy's, at spec.config; a config holding
// a secret configures only on the Node, so even a refusing guest passes;
// and a key field gets a throwaway key's handle.
func TestChecker(t *testing.T) {
	keySchema := map[string]any{"properties": map[string]any{
		"signer": map[string]any{"x-ruralz-key": map[string]any{"algorithm": "ES256", "operations": []any{"sign"}}},
		"token":  map[string]any{"x-ruralz-secret": true},
	}}
	ref := map[string]any{"secretRef": map[string]any{"provider": "env", "name": "RURALZ_SECRET_X"}}
	withSchema := func(s *v1alpha1.PluginSpec) *v1alpha1.PluginSpec { s.ConfigSchema = keySchema; return s }
	plugins := []hub.PluginCheck{
		checkPlugin("good", configuringGuest(0), headersSpec(), hub.PluginConfigCheck{Policy: "good-pol", Config: map[string]any{}}),
		checkPlugin("phases", continueGuest(), &v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIV1, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnResponse}}),
		checkPlugin("caps", continueGuest("request_header_get"), headersSpec()),
		checkPlugin("garbage", []byte("not wasm"), headersSpec()),
		checkPlugin("refuses", configuringGuest(1), headersSpec(), hub.PluginConfigCheck{Policy: "refused", Config: map[string]any{"a": "b"}}),
		checkPlugin("secret", configuringGuest(1), withSchema(headersSpec()), hub.PluginConfigCheck{Policy: "on-node", Config: map[string]any{"token": ref}}),
		checkPlugin("keyed", configuringGuest(0), withSchema(headersSpec()), hub.PluginConfigCheck{Policy: "keyed-pol", Config: map[string]any{"signer": ref}}),
	}
	got, err := Checker{}.Check(t.Context(), plugins)
	if err != nil {
		t.Fatal(err)
	}
	type want struct{ plugin, policy, code, path string }
	wants := []want{
		{"phases", "", CodeArtifact, "spec.image"},
		{"caps", "", CodeCapability, "spec.capabilities"},
		{"garbage", "", CodeCompile, "spec.image"},
		{"refuses", "refused", CodeConfigRejected, "spec.config"},
	}
	if len(got) != len(wants) {
		t.Fatalf("Check = %+v, want %d findings", got, len(wants))
	}
	for i, w := range wants {
		g := got[i]
		if g.Plugin != w.plugin || g.Policy != w.policy || g.Code != w.code || g.Path.String() != w.path || g.Message == "" {
			t.Errorf("finding %d = %+v, want %+v", i, g, w)
		}
	}
}

// sideBySideEnv names the variable of the process that TestChecksSideBySide starts.
const sideBySideEnv = "RURALZ_TEST_CHECKS_SIDE_BY_SIDE"

// TestChecksSideBySide: the first checks of a process run side by side without a data
// race in wazero. They have a process of their own, since in this one another test may
// have used the compiler before. The race detector tells of a race.
func TestChecksSideBySide(t *testing.T) {
	if os.Getenv(sideBySideEnv) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestChecksSideBySide$", "-test.count=1") //nolint:gosec // G204: the test binary itself, with fixed arguments.
		cmd.Env = append(os.Environ(), sideBySideEnv+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("the process of the checks: %v\n%s", err, out)
		}
		return
	}
	c := NewChecker(nil)
	var checks sync.WaitGroup
	for range 4 {
		checks.Go(func() {
			found, err := c.Check(t.Context(), []hub.PluginCheck{checkPlugin("p", continueGuest(), headersSpec())})
			if err != nil || len(found) != 0 {
				t.Errorf("Check = %+v, %v", found, err)
			}
		})
	}
	checks.Wait()
}

// TestCheckerCanceled: a canceled check returns the context's error.
func TestCheckerCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (Checker{}).Check(ctx, []hub.PluginCheck{checkPlugin("p", continueGuest(), headersSpec())}); err == nil {
		t.Error("Check on a canceled context succeeded")
	}
}

// TestCheckerCanceledWhileItCompiles: a check that is canceled while a Plugin
// compiles returns at once, as when a Ruralz Control replica loses its
// leadership, and the compile then ends without harm to the process.
func TestCheckerCanceledWhileItCompiles(t *testing.T) {
	gate := make(compileGate)
	ctx, cancel := context.WithCancel(t.Context())
	checked := make(chan error, 1)
	go func() {
		_, err := Checker{compileIn: gate.compile}.Check(ctx, []hub.PluginCheck{checkPlugin("p", continueGuest(), headersSpec())})
		checked <- err
	}()
	c := <-gate
	cancel()
	if err := <-checked; !errors.Is(err, context.Canceled) {
		t.Errorf("Check = %v, want context.Canceled", err)
	}
	close(c.open)
	<-c.ended
}

// TestCheckerGivesACompileUp: a Plugin whose compile passes the cold
// compilation limit in every attempt is a finding. The compiles still under
// way when the check returns end without harm to the process.
func TestCheckerGivesACompileUp(t *testing.T) {
	gate, clk := make(compileGate), clocktest.New(epoch())
	type result struct {
		findings []hub.PluginFinding
		err      error
	}
	checked := make(chan result, 1)
	go func() {
		found, err := Checker{Clock: clk, compileIn: gate.compile}.Check(t.Context(), []hub.PluginCheck{checkPlugin("slow", continueGuest(), headersSpec())})
		checked <- result{found, err}
	}()
	first := gate.giveUp(t, clk)
	close(gate.giveUp(t, clk).open) // It keeps the slot, so the third waits for its end.
	third := gate.giveUp(t, clk)
	r := <-checked
	if r.err != nil || len(r.findings) != 1 || r.findings[0].Plugin != "slow" || r.findings[0].Code != CodeCompile {
		t.Errorf("Check = %+v, %v, want one %s of the Plugin", r.findings, r.err, CodeCompile)
	}
	for _, c := range []gatedCompile{first, third} {
		close(c.open)
		<-c.ended
	}
}

// TestThrowawayKey: a throwaway key of every JWA algorithm fits its
// declaration as parsed material must.
func TestThrowawayKey(t *testing.T) {
	for _, alg := range []string{"HS256", "HS384", "HS512", "RS256", "PS512", "ES256", "ES384", "ES512", "EdDSA"} {
		k, err := throwawayKey(alg, keyOps(alg), Checker{}.rand())
		if err != nil {
			t.Errorf("%s: %v", alg, err)
			continue
		}
		h, _ := jwaHash(alg)
		switch {
		case alg[:2] == "HS" && len(k.secret) != h.Size():
			t.Errorf("%s: secret of %d bytes", alg, len(k.secret))
		case alg[:2] != "HS" && (k.signer == nil || !fits(alg, k.public)):
			t.Errorf("%s: key does not fit", alg)
		}
	}
	if _, err := throwawayKey("none", 0, Checker{}.rand()); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("throwawayKey(none) = %v", err)
	}
}

// sharedMemo is a filter.Shared for one snapshot.
type sharedMemo struct {
	mu sync.Mutex
	m  map[any]any
}

func (s *sharedMemo) Get(key any, build func() (any, error)) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.m[key]; ok {
		return v, nil
	}
	v, err := build()
	if err == nil {
		s.m[key] = v
	}
	return v, err
}

// TestAddRevisionCode: a snapshot's Plugins count their accounted code once
// per distinct digest, and the Build that passes the limit per Node fails
// with RZ-CFG-049; a new snapshot starts over.
func TestAddRevisionCode(t *testing.T) {
	d := func(b byte, accounted int64) *digestEntry {
		return &digestEntry{digest: revision.Sum([]byte{b}), accounted: accounted}
	}
	snap := &sharedMemo{m: map[any]any{}}
	a, b, c := d(1, 200<<20), d(2, 200<<20), d(3, 200<<20)
	for _, e := range []*digestEntry{a, b, a, b} {
		if err := addRevisionCode(snap, e); err != nil {
			t.Fatalf("within the limit: %v", err)
		}
	}
	err := addRevisionCode(snap, c)
	wantCode(t, err, CodeCompiledLimit)
	if IsTransient(err) {
		t.Error("the Revision's own code over the limit is transient, want deterministic")
	}
	if err := addRevisionCode(&sharedMemo{m: map[any]any{}}, c); err != nil {
		t.Errorf("a new snapshot: %v", err)
	}
	if err := addRevisionCode(nil, c); err != nil {
		t.Errorf("without shared state: %v", err)
	}
}

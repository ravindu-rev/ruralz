// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
)

// pushed is a pushed Bundle and who pushed it.
func pushed(t *testing.T, files map[string]string) Change {
	t.Helper()
	return Change{
		Files:  tree(t, files),
		Source: fleet.Source{Kind: fleet.SourcePush, Name: "user alice", Ref: "sha256:aa", Time: testTime(), Authors: []fleet.Author{{User: "alice", Verified: true}}},
		By:     By{Actor: audit.Actor{Kind: "user", Name: "alice"}, Role: "editor", Address: "192.0.2.7"},

		Ungated: true,
	}
}

// TestPush records a pushed Bundle that renders to the digest the push
// names, and refuses any other with its findings, recording no build.
func TestPush(t *testing.T) {
	r := newRig(t)
	c := pushed(t, shop(nil))
	rendered, err := r.Render(t.Context(), prod(), c.Files, false)
	if err != nil || !rendered.Succeeded() {
		t.Fatalf("Render = %+v, %v", rendered, err)
	}
	other := controlstore.Sum([]byte("another"))
	refused := func(name string, c Change, want controlstore.Digest, code, says string) {
		t.Helper()
		b, err := r.Push(t.Context(), prod(), c, want)
		if codeOf(err) != code || !strings.Contains(err.Error(), says) || b.ID != "" {
			t.Errorf("%s: Push = %+v, %v, want %s", name, b, err, code)
		}
		var with interface{ Diagnostics() json.RawMessage }
		if !errors.As(err, &with) || !strings.Contains(string(with.Diagnostics()), code) {
			t.Errorf("%s: the refusal carries no diagnostics", name)
		}
	}
	refused("another digest", c, other, CodeMismatch, "renders to "+rendered.Digest().String()+" for Environment prod, not to the "+other.String())
	refused("a Bundle with an error", pushed(t, shop(map[string]string{"upstreams.yaml": ""})), rendered.Digest(), "RZ-CFG-009", "orders")
	if n := len(r.builds(t, "prod")); n != 0 {
		t.Errorf("refused pushes recorded %d builds", n)
	}
	b, err := r.Push(t.Context(), prod(), c, rendered.Digest())
	if err != nil || b.Digest != rendered.Digest() || b.Source.Kind != fleet.SourcePush {
		t.Fatalf("Push = %+v, %v", b, err)
	}
	if meta := r.meta(t, b.Digest); meta.Source.Name != "user alice" || meta.Source.ApprovalsNeeded() != 1 || !meta.Source.Authored("alice") {
		t.Errorf("the pushed Revision's source is %+v", meta.Source)
	}
	want := []string{
		"user|alice|editor|192.0.2.7|revision.rejected|failure|Environment prod at pushed source tree sha256:aa: RZ-CFG-027",
		"user|alice|editor|192.0.2.7|revision.rejected|failure|Environment prod at pushed source tree sha256:aa: RZ-CFG-009",
		"user|alice|editor|192.0.2.7|revision.pushed|success|Environment prod at pushed source tree sha256:aa, which sources.allowUngated[] admits",
	}
	if a := r.audits(t); !slices.Equal(a, want) {
		t.Errorf("the audit log is %q", a)
	}
	if len(r.failed) != 0 {
		t.Errorf("refused pushes counted as failed branch heads: %q", r.failed)
	}
	// A commit built before and after a push stands for the branch: building
	// it again records nothing.
	one := r.mustBuild(t, prod(), "c1", shop(nil))
	hotfix := shop(map[string]string{"overlays/production/route.yaml": strings.Replace(overlayDoc, "3s", "6s", 1)})
	if _, err := r.Push(t.Context(), prod(), pushed(t, hotfix), r.digest(t, hotfix)); err != nil {
		t.Fatal(err)
	}
	if again := r.mustBuild(t, prod(), "c1", shop(nil)); again.ID != one.ID {
		t.Errorf("the branch head built again after a push: %+v", again)
	}
}

// TestPushGate refuses a push to an Environment that requires approval, and
// says in the audit log when sources.allowUngated[] admits one.
func TestPushGate(t *testing.T) {
	r := newRig(t)
	open := prod()
	open.Name, open.Spec.Promotion = "dev", nil
	digest := func(env fleet.Environment, c Change) controlstore.Digest {
		t.Helper()
		out, err := r.Render(t.Context(), env, c.Files, false)
		if err != nil || !out.Succeeded() {
			t.Fatalf("Render = %+v, %v", out, err)
		}
		return out.Digest()
	}
	c := pushed(t, shop(nil))
	for _, tt := range []struct {
		name    string
		env     fleet.Environment
		ungated bool
		code    string
		audit   string
	}{
		{"requires approval", prod(), false, CodeGate, "revision.rejected|failure|Environment prod at pushed source tree sha256:aa: RZ-CP-005"},
		{"admitted all the same", prod(), true, "", "revision.pushed|success|Environment prod at pushed source tree sha256:aa, which sources.allowUngated[] admits"},
		{"requires none", open, false, "", "revision.pushed|success|Environment dev at pushed source tree sha256:aa"},
		{"named without need", open, true, "", "revision.pushed|success|Environment dev at pushed source tree sha256:aa"},
	} {
		if tt.name == "named without need" {
			c = pushed(t, shop(map[string]string{"overlays/production/route.yaml": strings.Replace(overlayDoc, "3s", "6s", 1)}))
		}
		c.Ungated = tt.ungated
		b, err := r.Push(t.Context(), tt.env, c, digest(tt.env, c))
		if codeOf(err) != tt.code || (tt.code == "") != b.Succeeded() {
			t.Errorf("%s: Push = %+v, %v, want code %q", tt.name, b, err, tt.code)
		}
		if a := r.audits(t); a[len(a)-1] != "user|alice|editor|192.0.2.7|"+tt.audit {
			t.Errorf("%s: the audit log ends with %q", tt.name, a[len(a)-1])
		}
	}
	if n := len(r.builds(t, "prod")); n != 1 {
		t.Errorf("%d builds of prod are recorded, want the admitted one", n)
	}
}

// digest returns the digest files render to for prod.
func (r *rig) digest(t *testing.T, files map[string]string) controlstore.Digest {
	t.Helper()
	out, err := r.Render(t.Context(), prod(), tree(t, files), false)
	if err != nil || !out.Succeeded() {
		t.Fatalf("Render = %+v, %v", out, err)
	}
	return out.Digest()
}

// TestPreview renders an edited Bundle and compares it with the
// Environment's newest Revision, recording nothing.
func TestPreview(t *testing.T) {
	r := newRig(t)
	one := r.mustBuild(t, prod(), "c1", shop(nil))
	edited := shop(map[string]string{"overlays/production/route.yaml": strings.Replace(overlayDoc, "3s", "9s", 1)})
	p, err := r.Preview(t.Context(), prod(), tree(t, edited), false)
	if err != nil || !p.Succeeded() || p.Digest() != r.digest(t, edited) || !strings.Contains(string(p.Diff), `"digest": "`+one.Digest.String()) || !strings.Contains(string(p.Diff), `"to": "9s"`) {
		t.Errorf("Preview = %+v, %v", p, err)
	}
	edited["ruralz.yaml"] = "kind: ["
	if p, err = r.Preview(t.Context(), prod(), tree(t, edited), false); err != nil || p.Succeeded() || p.Diff != nil || !p.Digest().IsZero() || p.Code() != "RZ-CFG-001" {
		t.Errorf("Preview of a broken file = %+v, %v", p, err)
	}
	// Online, it checks the artifacts and still shows the diff.
	r.artifacts.plugins = errors.New("unreachable")
	edited = shop(map[string]string{"plugins.yaml": pluginDocs})
	if p, err = r.Preview(t.Context(), prod(), tree(t, edited), true); err != nil || p.Succeeded() || p.Code() != "RZ-CFG-028" || p.Digest().IsZero() || p.Diff == nil {
		t.Errorf("Preview online = %+v, %v", p, err)
	}
	if p, err = r.Preview(t.Context(), prod(), tree(t, edited), false); err != nil || !p.Succeeded() {
		t.Errorf("Preview offline = %+v, %v", p, err)
	}
	if r.store.Proposals != 1 {
		t.Errorf("previews took %d entries", r.store.Proposals-1)
	}
	// No more than Renders requests render at a time.
	for range Renders {
		r.renders <- struct{}{}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Preview(ctx, prod(), tree(t, edited), false); !errors.Is(err, context.Canceled) {
		t.Errorf("Preview past the bound = %v, want it to wait for ctx", err)
	}
	if _, err := r.Push(ctx, prod(), pushed(t, edited), one.Digest); !errors.Is(err, context.Canceled) {
		t.Errorf("Push past the bound = %v, want it to wait for ctx", err)
	}
	if _, err := r.Diff(ctx, Recorded{"prod", one.Digest}, Recorded{"prod", one.Digest}); !errors.Is(err, context.Canceled) {
		t.Errorf("Diff past the bound = %v, want it to wait for ctx", err)
	}
}

// TestDiff compares any two recorded Revisions of an Environment.
func TestDiff(t *testing.T) {
	r := newRig(t)
	one := r.mustBuild(t, prod(), "c1", shop(nil))
	r.mustBuild(t, prod(), "c2", shop(map[string]string{"overlays/production/route.yaml": strings.Replace(overlayDoc, "3s", "4s", 1)}))
	three := r.mustBuild(t, prod(), "c3", shop(map[string]string{"overlays/production/route.yaml": strings.Replace(overlayDoc, "3s", "5s", 1)}))
	b, err := r.Diff(t.Context(), Recorded{"prod", three.Digest}, Recorded{"prod", one.Digest})
	if err != nil || !strings.Contains(string(b), `"from": "5s"`) || !strings.Contains(string(b), `"to": "3s"`) || !strings.Contains(string(b), `"environment": "prod"`) {
		t.Errorf("Diff = %s, %v", b, err)
	}
	if b, err = r.Diff(t.Context(), Recorded{"prod", controlstore.Digest{}}, Recorded{"prod", one.Digest}); err != nil || !strings.Contains(string(b), `"added": 3`) {
		t.Errorf("Diff from nothing = %s, %v", b, err)
	}
	if _, err = r.Diff(t.Context(), Recorded{"prod", controlstore.Sum([]byte("none"))}, Recorded{"prod", one.Digest}); err == nil {
		t.Error("Diff from a Revision that is not recorded succeeded")
	}
	// Two Environments' Revisions compare as the review of a promotion.
	dev := prod()
	dev.Name, dev.Spec.Overlay = "dev", ""
	two := r.mustBuild(t, dev, "c3", shop(nil))
	if b, err = r.Diff(t.Context(), Recorded{"dev", two.Digest}, Recorded{"prod", one.Digest}); err != nil || strings.Count(string(b), `"environment": "dev"`) != 1 || strings.Count(string(b), `"environment": "prod"`) != 1 {
		t.Errorf("Diff from another Environment = %s, %v", b, err)
	}
	// Content no release reads compares as nothing.
	old := controlstore.Object{Kind: controlstore.KindRevision, Format: "ruralz.canonical.v0", Data: []byte(`{"format":"ruralz.canonical.v0"}`)}
	if err := r.store.PutContent(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	if b, err = r.Diff(t.Context(), Recorded{"prod", old.Digest()}, Recorded{"prod", one.Digest}); err != nil || !strings.Contains(string(b), `"added": 3`) {
		t.Errorf("Diff from a Revision this release does not read = %s, %v", b, err)
	}
}

// fullStore refuses the entries that record a Revision as too large.
type fullStore struct{ *controlstoretest.Store }

func (s fullStore) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	if len(p.Content) > 0 {
		return controlstore.Result{}, fmt.Errorf("%w: 1100000 bytes", controlstore.ErrEntryTooLarge)
	}
	return s.Store.Propose(ctx, p)
}

// TestTooLarge fails the build of a Revision whose record no entry holds,
// and refuses such a push.
func TestTooLarge(t *testing.T) {
	r := newRig(t, func(r *rig, o *Options) { o.Store = fullStore{r.store} })
	b, err := r.Build(t.Context(), prod(), Change{Files: tree(t, shop(nil)), Source: commit("c1")})
	if err != nil || b.Code != "RZ-CFG-001" || b.Retry || !strings.Contains(string(b.Diagnostics), "one entry of the Control Store") {
		t.Errorf("Build = %+v, %v, want RZ-CFG-001", b, err)
	}
	c := pushed(t, shop(nil))
	if _, err := r.Push(t.Context(), prod(), c, r.digest(t, shop(nil))); codeOf(err) != "RZ-CFG-001" {
		t.Errorf("Push = %v, want RZ-CFG-001", err)
	}
	if n := len(r.builds(t, "prod")); n != 1 {
		t.Errorf("%d builds, want the commit's alone", n)
	}
}

// TestFindingAboutEnvironment points a finding about the overlay an
// Environment names to where its definition does so, and to nowhere when no
// file holds the definition. The Environment is one the pipeline renders
// for, so nothing of it is found in the Bundle.
func TestFindingAboutEnvironment(t *testing.T) {
	r := newRig(t)
	at := &fleet.Position{File: "control/environments.yaml", Line: 6, Column: 12}
	missing := func(name string) string {
		return `error RZ-CFG-009 Environment/prod spec.overlay: overlay directory "overlays/` + name + `" does not exist`
	}
	for _, tt := range []struct {
		name    string
		overlay string
		at      *fleet.Position
		want    string
	}{
		{"named in a file", "nowhere", at, "control/environments.yaml:6:12 " + missing("nowhere/")},
		{"named in no file", "nowhere", nil, "- " + missing("nowhere/")},
		{"an empty name in a file", "", at, "control/environments.yaml:6:12 error RZ-CFG-009 Environment/prod spec.overlay:"},
		{"no name", "", nil, ""},
	} {
		env := prod()
		env.Spec.Overlay, env.OverlayAt = tt.overlay, tt.at
		got, err := r.Render(t.Context(), env, tree(t, shop(nil)), false)
		if err != nil {
			t.Fatalf("%s: Render: %v", tt.name, err)
		}
		var text strings.Builder
		if err := diag.WriteText(&text, got.Findings); err != nil {
			t.Fatal(err)
		}
		if tt.want == "" && len(got.Findings) > 0 || !strings.HasPrefix(text.String(), tt.want) || tt.want != "" && len(got.Findings) != 1 {
			t.Errorf("%s: the findings are %q, want %q", tt.name, text.String(), tt.want)
		}
		for _, d := range got.Findings {
			if len(d.Related) != 0 {
				t.Errorf("%s: the finding names other places: %+v", tt.name, d.Related)
			}
		}
	}
}

// secretive is a file of n warnings: an Upstream whose annotations each
// name a variable that looks like a secret.
func secretive(n int) string {
	var b strings.Builder
	b.WriteString("apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata:\n  name: noted\n  annotations:\n")
	for i := range n {
		fmt.Fprintf(&b, "    note-%d: ${API_TOKEN}\n", i)
	}
	return b.String() + "spec: {protocol: http, endpoints: [{address: \"noted:80\"}]}\n"
}

// TestAnswersAreComplete keeps in a build's record as many findings as it
// holds and says how many it leaves out, while an answer carries all of
// them, as ruralz bundle validate prints them.
func TestAnswersAreComplete(t *testing.T) {
	const n = 1500
	r := newRig(t)
	env := prod()
	env.Spec.Variables["API_TOKEN"] = "none"
	warned := shop(map[string]string{"noted.yaml": secretive(n)})
	broken := shop(map[string]string{"noted.yaml": secretive(n), "upstreams.yaml": ""})
	whole := func(name string, encoded json.RawMessage, want int) {
		t.Helper()
		var list diag.List
		if err := json.Unmarshal(encoded, &list); err != nil || len(list) != want || len(encoded) <= MaxDiagnosticsBytes {
			t.Errorf("%s: %d findings of %d bytes, %v, want all %d", name, len(list), len(encoded), err, want)
		}
	}
	cut := func(name string, encoded json.RawMessage, of int) {
		t.Helper()
		var list diag.List
		if err := json.Unmarshal(encoded, &list); err != nil || len(encoded) > MaxDiagnosticsBytes+1000 || len(list) == 0 {
			t.Fatalf("%s: %d findings of %d bytes, %v", name, len(list), len(encoded), err)
		}
		last := list[len(list)-1]
		if want := fmt.Sprintf("%d of %d are left out", of-(len(list)-1), of); last.Code != "RZ-CFG-001" || !strings.HasSuffix(last.Message, want) {
			t.Errorf("%s: the record ends with %+v, want %q", name, last, want)
		}
	}
	p, err := r.Preview(t.Context(), env, tree(t, warned), false)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := p.Diagnostics()
	if err != nil || !p.Succeeded() {
		t.Fatalf("Preview = %+v, %v", p.Findings[:min(len(p.Findings), 3)], err)
	}
	whole("Preview", encoded, n)
	var printed, compact bytes.Buffer
	if err := errors.Join(diag.WriteJSON(&printed, p.Findings), json.Compact(&compact, printed.Bytes())); err != nil || !bytes.Equal(encoded, compact.Bytes()) {
		t.Errorf("Preview answers other bytes than the JSON form of its findings, %v", err)
	}

	b, err := r.Push(t.Context(), env, pushed(t, warned), p.Digest())
	if err != nil || !b.Succeeded() {
		t.Fatalf("Push = %+v, %v", b.Digest, err)
	}
	whole("Push", b.Diagnostics, n)
	cut("the pushed build", r.builds(t, "prod")[0].Diagnostics, n)

	_, err = r.Push(t.Context(), env, pushed(t, broken), p.Digest())
	var with interface{ Diagnostics() json.RawMessage }
	if !errors.As(err, &with) {
		t.Fatalf("Push of a Bundle with an error = %v", err)
	}
	whole("a refused Push", with.Diagnostics(), n+1)

	failed, err := r.Build(t.Context(), env, Change{Files: tree(t, broken), Source: commit("c1")})
	if err != nil || failed.Succeeded() {
		t.Fatalf("Build = %+v, %v", failed.Digest, err)
	}
	cut("the failed build", failed.Diagnostics, n+1)
}

// TestFileOverLimit records the finding about a file that is larger than a
// Bundle may be, as ruralz bundle validate reports it, and asks for no other
// try: the source files are kept only with a Revision.
func TestFileOverLimit(t *testing.T) {
	r := newRig(t)
	files := fstest.MapFS{"ruralz.yaml": {Data: []byte(gatewayDoc)}, "big.yaml": {Data: bytes.Repeat([]byte("#"), int(loader.DefaultMaxSourceBytes)+1)}}
	env := fleet.Environment{Name: "dev"}
	b, err := r.Build(t.Context(), env, Change{Files: files, Source: commit("c1")})
	if err != nil || b.Code != "RZ-CFG-001" || b.Retry || !strings.Contains(string(b.Diagnostics), `"file":"big.yaml","line":1,"column":67108865`) {
		t.Errorf("Build = %s %t %s, %v, want RZ-CFG-001 at the first byte past the limit", b.Code, b.Retry, b.Diagnostics, err)
	}
}

// opens counts the times each file of a tree is opened.
type opens struct {
	fs.FS
	n map[string]int
}

func (o opens) Open(name string) (fs.File, error) {
	o.n[name]++
	return o.FS.Open(name)
}

// TestRendersReadOnce keeps the source files with a Revision that is
// recorded for the first time and with nothing else: a render that records
// none opens the files as often as the pipeline does.
func TestRendersReadOnce(t *testing.T) {
	r := newRig(t)
	files := opens{tree(t, shop(nil)), map[string]int{}}
	if _, err := r.p.Run(t.Context(), pipeline.Request{Source: loader.Source{FS: files, Path: "."}, Selected: selected(prod())}); err != nil {
		t.Fatal(err)
	}
	pipelined := maps.Clone(files.n)
	same := func(name string, err error) {
		t.Helper()
		if err != nil || !maps.Equal(files.n, pipelined) {
			t.Errorf("%s opened %v, %v, want %v", name, files.n, err, pipelined)
		}
		clear(files.n)
	}
	clear(files.n)
	_, err := r.Preview(t.Context(), prod(), files, false)
	same("Preview", err)
	if _, err := r.Build(t.Context(), prod(), Change{Files: files, Source: commit("c1")}); err != nil {
		t.Fatal(err)
	}
	clear(files.n)
	_, err = r.Build(t.Context(), prod(), Change{Files: files, Source: commit("c2")})
	same("Build of a recorded Revision", err)
	files.FS = tree(t, shop(map[string]string{"upstreams.yaml": ""}))
	_, err = r.Build(t.Context(), prod(), Change{Files: files, Source: commit("c3")})
	delete(pipelined, "upstreams.yaml")
	same("Build of a Bundle with an error", err)
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/unserved"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
)

// Tests of what a run says of the items that its build does not serve
// (docs/architecture/02-configuration-model.md "Diagnostics and source map").
// Their builds are of milestones, and their served-feature table is that of
// internal/testkit/unserved, so no release of this source changes them: what M4
// delivers is not served by a build of M3, and a Policy type of M3 is not served
// by one of M2.

// eventsDoc is a kafka Upstream with messaging, two uses of what milestone M4
// delivers, on lines 6 and 9.
const eventsDoc = `apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: events
spec:
  protocol: kafka
  endpoints: [{address: "kafka.internal:9092"}]
  messaging:
    topic: orders
`

// stockDoc is a nats Upstream, which milestone M4 delivers, on line 6.
const stockDoc = `apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: stock
spec:
  protocol: nats
  endpoints: [{address: "nats.internal:4222"}]
`

// guardDoc is a Policy of a type that milestone M3 delivers, on line 6.
const guardDoc = `apiVersion: ruralz/v1beta1
kind: Policy
metadata:
  name: guard
spec:
  type: ai.guardrail
  config: {detectors: [{name: key, pattern: "sk-[a-z]+"}]}
`

// warning returns the text form of an RZ-CFG-040 warning at a place.
func warning(at, what, tag string) string {
	return at + ": " + what + " is not served by this release (" + tag + ")"
}

// newWarner returns a Pipeline of a build that serves s, in every apiVersion,
// and warns of the rest, as that of ruralz does.
func newWarner(t testing.TB, s milestone.Serving) *Pipeline {
	t.Helper()
	return newPipeline(t, Options{Serving: &s, Registry: unserved.Registry(s), Converters: versions.All(), WarnUnserved: true})
}

// TestWarnUnserved warns of each use of what the build does not serve, whether
// a Route reaches it or not, beside whatever else the run finds, and leaves the
// Bundle its Revision, the one it has without the warnings.
func TestWarnUnserved(t *testing.T) {
	m2, m3 := milestone.Serving{Release: 2}, milestone.Serving{Release: 3}
	kafka := warning("events.yaml:6:13 warning RZ-CFG-040 Upstream/events spec.protocol", `protocol "kafka"`, "Planned (M4: Event publishing)")
	messaging := warning("events.yaml:9:5 warning RZ-CFG-040 Upstream/events spec.messaging", `field "messaging"`, "Planned (M4: Event publishing)")
	guard := warning("p.yaml:6:9 warning RZ-CFG-040 Policy/guard spec.type", `Policy type "ai.guardrail"`, "Planned (M3: AI gateway)")
	orders := docs(upstreamDoc("orders"), routeDoc("a", "orders", ""))
	for _, tt := range []struct {
		name     string
		serving  milestone.Serving
		files    map[string]string
		want     []string
		revision bool
	}{
		{"nothing", m3, map[string]string{"orders.yaml": orders}, nil, true},
		{
			"two uses in an Upstream that no Route reaches", m3,
			map[string]string{"orders.yaml": orders, "events.yaml": eventsDoc},
			[]string{kafka, messaging},
			true,
		},
		{
			"the same use in two Upstreams", m3,
			map[string]string{"stock.yaml": docs(stockDoc, strings.Replace(stockDoc, "name: stock", "name: spare", 1))},
			[]string{
				warning("stock.yaml:6:13 warning RZ-CFG-040 Upstream/stock spec.protocol", `protocol "nats"`, "Planned (M4: Event publishing)"),
				warning("stock.yaml:14:13 warning RZ-CFG-040 Upstream/spare spec.protocol", `protocol "nats"`, "Planned (M4: Event publishing)"),
			},
			true,
		},
		{
			"a Policy type", m2,
			map[string]string{"orders.yaml": orders, "p.yaml": guardDoc},
			[]string{guard},
			true,
		},
		{
			"what a release of the milestone before serves", m2,
			map[string]string{"orders.yaml": orders, "events.yaml": eventsDoc, "p.yaml": guardDoc},
			[]string{kafka, messaging, guard},
			true,
		},
		{
			"what a preview build adds to it",
			milestone.Serving{Release: 2, InProgress: true},
			map[string]string{"orders.yaml": orders, "events.yaml": eventsDoc, "p.yaml": guardDoc},
			[]string{kafka, messaging},
			true,
		},
		{
			"beside an error of the same Bundle", m3,
			map[string]string{"events.yaml": eventsDoc, "r.yaml": routeDoc("a", "ordrs", "")},
			[]string{kafka, messaging, `r.yaml:9:13 error RZ-CFG-009 Route/a spec.upstreams[name=ordrs].name: Upstream "ordrs" not found`},
			false,
		},
		{
			"a resource that fails its schema", m3,
			map[string]string{"orders.yaml": orders, "events.yaml": eventsDoc + "  unknown: 1\n"},
			[]string{`events.yaml:10:3 error RZ-CFG-006 Upstream/events spec.unknown: unknown field "unknown"`},
			false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.files["ruralz.yaml"] = gatewayDoc
			got := run(t, newWarner(t, tt.serving), bundle(tt.files), Request{})
			wantTexts(t, "a Pipeline that warns", got.Diagnostics, tt.want...)
			if got.HasErrors() == tt.revision || (got.Validated != nil) != tt.revision {
				t.Fatalf("HasErrors %v and a Revision %v, want a Revision %v", got.HasErrors(), got.Validated != nil, tt.revision)
			}
			plain := run(t, newPipeline(t, Options{Serving: &tt.serving, Registry: unserved.Registry(tt.serving), Converters: versions.All()}), bundle(tt.files), Request{})
			if n := len(withCode(plain.Diagnostics, registry.CodeUnserved)); n != 0 {
				t.Errorf("a Pipeline that does not warn has %d findings of %s", n, registry.CodeUnserved)
			}
			if tt.revision && (plain.Validated == nil || plain.Validated.Revision.Digest != got.Validated.Revision.Digest) {
				t.Error("the warnings change the Revision")
			}
		})
	}
}

// TestWarnUnservedPerEnvironment: a run for every Environment warns in each one
// whose overlay uses what the build does not serve, naming the Environment.
func TestWarnUnservedPerEnvironment(t *testing.T) {
	m := bundle(map[string]string{
		"ruralz.yaml":                gatewayDoc,
		"u.yaml":                     docs(upstreamDoc("orders"), upstreamDoc("spare")),
		"r.yaml":                     routeDoc("a", "orders", ""),
		"overlays/prod/spare.yaml":   "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: spare}\nspec:\n  protocol: kafka\n",
		"overlays/prod/events.yaml":  eventsDoc,
		"overlays/staging/unit.yaml": upstreamDoc("unit"),
	})
	res := runEach(t, newWarner(t, milestone.Serving{Release: 3}), m, docs(environmentDoc("staging", " {}"), environmentDoc("prod", " {}")))
	if len(res.Runs) != 2 || res.HasErrors() {
		t.Fatalf("%d runs, HasErrors %v", len(res.Runs), res.HasErrors())
	}
	wantClean(t, "shared", res.Shared)
	wantClean(t, "staging", res.Runs[0].Diagnostics)
	const planned = "is not served by this release (Planned (M4: Event publishing)) [environment=prod]"
	wantTexts(t, "prod", res.Runs[1].Diagnostics,
		`overlays/prod/events.yaml:6:13 warning RZ-CFG-040 Upstream/events spec.protocol: protocol "kafka" `+planned,
		`overlays/prod/events.yaml:9:5 warning RZ-CFG-040 Upstream/events spec.messaging: field "messaging" `+planned,
		`overlays/prod/spare.yaml:5:13 warning RZ-CFG-040 Upstream/spare spec.protocol: protocol "kafka" `+planned)
}

// TestWarnUnservedOfARevision: canonical content, which another release may
// have made, gets no warning, whatever it uses.
func TestWarnUnservedOfARevision(t *testing.T) {
	p := newWarner(t, milestone.Serving{Release: 3})
	res := run(t, p, bundle(map[string]string{"ruralz.yaml": gatewayDoc, "events.yaml": eventsDoc}), Request{})
	if res.Validated == nil || len(res.Diagnostics) != 2 {
		t.Fatalf("a Revision %v with the diagnostics %q", res.Validated != nil, texts(res.Diagnostics))
	}
	rev := res.Validated.Revision
	again, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: rev.Content, Digest: rev.Digest})
	if err != nil {
		t.Fatal(err)
	}
	wantClean(t, "the Revision", again.Diagnostics)
	if again.Validated == nil || again.Validated.Revision.Digest != rev.Digest {
		t.Errorf("canonical re-entry: %+v", again.Validated)
	}
}

// TestUnserved: the errors with which a Node refuses the Revision are the
// warnings of the run, at the same places, in the same words and order.
func TestUnserved(t *testing.T) {
	p := newWarner(t, milestone.Serving{Release: 2})
	res := run(t, p, bundle(map[string]string{"ruralz.yaml": gatewayDoc, "events.yaml": eventsDoc, "p.yaml": guardDoc, "stock.yaml": stockDoc}), Request{})
	if res.Validated == nil {
		t.Fatalf("no Revision: %q", texts(res.Diagnostics))
	}
	got, err := p.Unserved(res.Validated.Bundle, res.Files)
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(res.Diagnostics)
	for i := range want {
		want[i].Severity = diag.SeverityError
	}
	if len(want) != 4 {
		t.Errorf("%d warnings, want 4: %q", len(want), texts(want))
	}
	wantTexts(t, "Unserved", got, texts(want)...)
}

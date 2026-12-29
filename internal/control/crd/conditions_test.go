// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// textOf returns a condition as tests write it: "status reason: message".
func textOf(c fleet.Condition) string { return c.Status + " " + c.Reason + ": " + c.Message }

// snapshotOf returns a set of objects, each "Kind/name".
func snapshotOf(ids ...string) *snapshot {
	sn := &snapshot{byID: map[diag.ResourceID]*entry{}, number: 1}
	for _, id := range ids {
		k, name, _ := strings.Cut(id, "/")
		e := newEntry(v1alpha1.Kind(k), kube.Object{Name: name, Spec: []byte(`{}`), Created: testTime()})
		sn.entries = append(sn.entries, e)
		sn.byID[e.id] = e
	}
	sn.ref = reference(sn.entries, false)
	sn.refs = []string{sn.ref}
	return sn
}

func TestErrorsBecomeConditions(t *testing.T) {
	const (
		ok       = "True Accepted: " + acceptedText
		resolves = "True ResolvedRefs: " + resolvedText
		later    = "Unknown NotChecked: " + notAcceptedText
	)
	about := func(id, code string, path ...string) diag.Diagnostic {
		d := diag.Diagnostic{Code: code, Severity: diag.SeverityError, Message: "wrong"}
		if k, name, ok := strings.Cut(id, "/"); ok {
			d.Resource = &diag.ResourceID{Kind: k, Name: name}
		}
		for _, p := range path {
			d.Path = append(d.Path, diag.Field(p))
		}
		return d
	}
	in := func(file, code string) diag.Diagnostic {
		return diag.Diagnostic{Code: code, Severity: diag.SeverityError, Message: "wrong", Location: diag.Location{File: file, Line: 1}}
	}
	hinted := about("Route/orders", "RZ-CFG-009", "spec", "upstream")
	hinted.Hint = `did you mean "order"?`
	warning := about("Route/orders", "RZ-CFG-013")
	warning.Severity = diag.SeverityWarning
	for _, tc := range []struct {
		name  string
		diags diag.List
		over  bool
		// want is the two conditions of objects, and others those of any
		// other object.
		want   map[string][2]string
		others [2]string
	}{
		{"schema", diag.List{about("Route/orders", "RZ-CFG-005", "spec", "x"), about("Route/orders", "RZ-CFG-006"), about("Route/orders", "RZ-CFG-020")}, false, map[string][2]string{
			"Route/orders": {"False InvalidSpec: RZ-CFG-005 at spec.x: wrong, and 2 more", later},
		}, [2]string{ok, resolves}},
		{"reference", diag.List{hinted}, false, map[string][2]string{
			"Route/orders": {ok, `False RefNotFound: RZ-CFG-009 at spec.upstream: wrong (did you mean "order"?)`},
		}, [2]string{ok, resolves}},
		{"schema and reference", diag.List{about("Route/orders", "RZ-CFG-009"), about("Route/orders", "RZ-CFG-018")}, false, map[string][2]string{
			"Route/orders": {"False InvalidSpec: RZ-CFG-018: wrong", "False RefNotFound: RZ-CFG-009: wrong"},
		}, [2]string{ok, resolves}},
		{"artifacts", diag.List{about("Plugin/geo", "RZ-CFG-028"), about("Policy/opa", "RZ-CFG-054"), about("Plugin/signed", "RZ-CFG-033")}, false, map[string][2]string{
			"Plugin/geo":    {ok, "False RefNotFound: RZ-CFG-028: wrong"},
			"Policy/opa":    {ok, "False RefNotFound: RZ-CFG-054: wrong"},
			"Plugin/signed": {ok, "False RefNotFound: RZ-CFG-033: wrong"},
		}, [2]string{ok, resolves}},
		{"pinned content", diag.List{about("Upstream/order", "RZ-CFG-027", "spec", "grpc", "descriptors"), about("Route/orders", "RZ-CFG-063", "spec", "graphql", "supergraph")}, false, map[string][2]string{
			"Upstream/order": {ok, "False RefNotFound: RZ-CFG-027 at spec.grpc.descriptors: wrong"},
			"Route/orders":   {ok, "False RefNotFound: RZ-CFG-063 at spec.graphql.supergraph: wrong"},
		}, [2]string{ok, resolves}},
		{"Plugin without a digest", diag.List{about("Plugin/geo", "RZ-CFG-021", "spec", "image"), about("Plugin/signed", "RZ-CFG-021", "spec", "configSchema"), about("Policy/opa", "RZ-CFG-021", "spec", "image")}, false, map[string][2]string{
			"Plugin/geo":    {ok, "False PluginDigestMissing: RZ-CFG-021 at spec.image: wrong"},
			"Plugin/signed": {"False InvalidSpec: RZ-CFG-021 at spec.configSchema: wrong", later},
			"Policy/opa":    {"False InvalidSpec: RZ-CFG-021 at spec.image: wrong", later},
		}, [2]string{ok, resolves}},
		{"guardrail", diag.List{about("Route/orders", "RZ-CFG-019"), about("Route/pay", "RZ-CFG-019"), about("Route/pay", "RZ-CFG-005")}, false, map[string][2]string{
			"Route/orders": {"False GuardrailViolation: RZ-CFG-019: wrong", later},
			"Route/pay":    {"False InvalidSpec: RZ-CFG-005: wrong, and 1 more", later},
		}, [2]string{ok, resolves}},
		{"by file", diag.List{in("routes/orders.json", "RZ-CFG-010"), in(loader.RootFile, "RZ-CFG-011")}, false, map[string][2]string{
			"Route/orders": {"False InvalidSpec: RZ-CFG-010: wrong", later},
			"Gateway/shop": {"False InvalidSpec: RZ-CFG-011: wrong", later},
		}, [2]string{ok, resolves}},
		{"no Gateway", diag.List{{Code: "RZ-CFG-016", Severity: diag.SeverityError, Message: "none"}}, false, nil, [2]string{ok, resolves}},
		{"the checks ended", diag.List{about("Route/orders", "RZ-CFG-009"), {Code: "RZ-CFG-001", Severity: diag.SeverityError, Message: "too many diagnostics"}}, false, map[string][2]string{
			"Route/orders": {"Unknown NotChecked: RZ-CFG-001: too many diagnostics", "False RefNotFound: RZ-CFG-009: wrong"},
		}, [2]string{"Unknown NotChecked: RZ-CFG-001: too many diagnostics", "Unknown NotChecked: RZ-CFG-001: too many diagnostics"}},
		{"unusable Environment", diag.List{about("Environment/staging", "RZ-CFG-009")}, false, nil, [2]string{"Unknown NotChecked: RZ-CFG-009: wrong", "Unknown NotChecked: RZ-CFG-009: wrong"}},
		{"past the limits", diag.List{in("routes/pay.json", "RZ-CFG-002")}, true, map[string][2]string{
			"Route/pay": {"False InvalidSpec: RZ-CFG-002: wrong", later},
		}, [2]string{"Unknown NotChecked: RZ-CFG-002: wrong", "Unknown NotChecked: RZ-CFG-002: wrong"}},
		{"warnings only beside an error", diag.List{warning, about("Route/pay", "RZ-CFG-005")}, false, map[string][2]string{
			"Route/pay": {"False InvalidSpec: RZ-CFG-005: wrong", later},
		}, [2]string{ok, resolves}},
		{"no diagnostics", nil, false, nil, [2]string{"Unknown NotChecked: RZ-CFG-045: the build failed", "Unknown NotChecked: RZ-CFG-045: the build failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sn := snapshotOf("Gateway/shop", "Plugin/geo", "Plugin/signed", "Policy/opa", "Route/orders", "Route/pay", "Upstream/order")
			sn.over = tc.over
			build := fleet.Build{Code: "RZ-CFG-045"}
			if tc.diags != nil {
				build.Code = tc.diags.FirstErrorCode()
				var err error
				if build.Diagnostics, err = json.Marshal(tc.diags); err != nil {
					t.Fatal(err)
				}
			}
			p := problemsOf(sn, build)
			for _, e := range sn.entries {
				want, listed := tc.want[e.id.Kind+"/"+e.id.Name]
				if !listed {
					want = tc.others
				}
				accepted, resolved := p.checks(e.id, func(l diag.List) string { return wording(l, false) })
				if got := [2]string{textOf(accepted), textOf(resolved)}; got != want {
					t.Errorf("%s/%s has\n%q\nwant\n%q", e.id.Kind, e.id.Name, got, want)
				}
			}
		})
	}
}

// TestPipelineErrorsBecomeConditions runs the pipeline itself over broken
// namespaces: each error reaches the object it is about, by the resource or
// the file it names.
func TestPipelineErrorsBecomeConditions(t *testing.T) {
	p := newPipeline(t)
	const (
		gateway  = `{"listeners":[{"name":"http","port":8080,"protocol":"http"}]}`
		upstream = `{"protocol":"http","endpoints":[{"address":"10.0.0.1:80"%s}]}`
		route    = `{"match":{"path":{"prefix":"/%s"}},"upstreams":[{"name":%q}]}`
	)
	sound := fmt.Sprintf(upstream, "")
	deep := strings.Repeat(`{"a":`, 70) + "1" + strings.Repeat("}", 70)
	for _, tc := range []struct {
		name    string
		objects map[v1alpha1.Kind]map[string]string
		// want is "Accepted reason, ResolvedRefs reason" of each object.
		want map[string]string
		// ended reports checks that ended early.
		ended bool
	}{
		{
			"missing reference",
			map[v1alpha1.Kind]map[string]string{
				v1alpha1.KindGateway: {"shop": gateway}, v1alpha1.KindUpstream: {"order": sound},
				v1alpha1.KindRoute: {"a": fmt.Sprintf(route, "a", "orders"), "b": fmt.Sprintf(route, "b", "order")},
			},
			map[string]string{"Gateway/shop": "Accepted ResolvedRefs", "Upstream/order": "Accepted ResolvedRefs", "Route/a": "Accepted RefNotFound", "Route/b": "Accepted ResolvedRefs"},
			false,
		},
		{
			"unknown field",
			map[v1alpha1.Kind]map[string]string{
				v1alpha1.KindGateway: {"shop": gateway}, v1alpha1.KindUpstream: {"orders": fmt.Sprintf(upstream, `,"nonsense":1`)},
				v1alpha1.KindRoute: {"a": fmt.Sprintf(route, "a", "orders")},
			},
			map[string]string{"Gateway/shop": "Accepted ResolvedRefs", "Upstream/orders": "InvalidSpec NotChecked", "Route/a": "Accepted ResolvedRefs"},
			false,
		},
		{
			"Plugin without a digest",
			map[v1alpha1.Kind]map[string]string{
				v1alpha1.KindGateway: {"shop": gateway}, v1alpha1.KindPlugin: {"geo": `{"image":"registry.example/geo:1","abi":"ruralz.plugin.v1","phases":["onRequestHeaders"]}`},
			},
			map[string]string{"Gateway/shop": "Accepted ResolvedRefs", "Plugin/geo": "Accepted PluginDigestMissing"},
			false,
		},
		{
			"pinned file that is missing",
			map[v1alpha1.Kind]map[string]string{
				v1alpha1.KindGateway:  {"shop": gateway},
				v1alpha1.KindUpstream: {"cart": `{"protocol":"grpc","endpoints":[{"address":"10.0.0.1:80"}],"grpc":{"descriptors":{"file":"cart.pb","digest":"sha256:` + strings.Repeat("3", 64) + `"}}}`, "orders": sound},
			},
			map[string]string{"Gateway/shop": "Accepted ResolvedRefs", "Upstream/cart": "Accepted RefNotFound", "Upstream/orders": "Accepted ResolvedRefs"},
			false,
		},
		{
			"no Gateway",
			map[v1alpha1.Kind]map[string]string{v1alpha1.KindUpstream: {"orders": sound}, v1alpha1.KindRoute: {"a": fmt.Sprintf(route, "a", "nowhere")}},
			map[string]string{"Upstream/orders": "Accepted ResolvedRefs", "Route/a": "Accepted RefNotFound"},
			false,
		},
		{
			"two Gateways",
			map[v1alpha1.Kind]map[string]string{v1alpha1.KindGateway: {"shop": gateway, "store": gateway}, v1alpha1.KindUpstream: {"orders": sound}},
			map[string]string{"Gateway/shop": "Accepted ResolvedRefs", "Gateway/store": "InvalidSpec NotChecked", "Upstream/orders": "Accepted ResolvedRefs"},
			false,
		},
		{
			"undefined variable",
			map[v1alpha1.Kind]map[string]string{
				v1alpha1.KindGateway:  {"shop": gateway},
				v1alpha1.KindUpstream: {"orders": `{"protocol":"http","endpoints":[{"address":"${NOWHERE}"}]}`, "pay": sound},
			},
			map[string]string{"Gateway/shop": "Accepted ResolvedRefs", "Upstream/orders": "InvalidSpec NotChecked", "Upstream/pay": "Accepted ResolvedRefs"},
			false,
		},
		{
			// A file error of RZ-CFG-001 may be a limit that ended the run.
			"nested too deep",
			map[v1alpha1.Kind]map[string]string{
				v1alpha1.KindGateway: {"shop": gateway}, v1alpha1.KindPolicy: {"deep": `{"type":"headers","config":` + deep + `}`}, v1alpha1.KindUpstream: {"orders": sound},
			},
			map[string]string{"Gateway/shop": "NotChecked NotChecked", "Policy/deep": "InvalidSpec NotChecked", "Upstream/orders": "NotChecked NotChecked"},
			true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sn := &snapshot{byID: map[diag.ResourceID]*entry{}}
			for _, k := range bundleKinds() {
				for name, spec := range tc.objects[k.name] {
					e := newEntry(k.name, kube.Object{Name: name, Spec: []byte(spec)})
					sn.entries = append(sn.entries, e)
					sn.byID[e.id] = e
				}
			}
			slices.SortFunc(sn.entries, func(a, b *entry) int { return compareIDs(a.id, b.id) })
			files, err := assemble(t.Context(), sn.entries, convert.Default())
			if err != nil {
				t.Fatal(err)
			}
			res, err := p.Run(t.Context(), requestOf(files))
			if err != nil || !res.Diagnostics.HasErrors() {
				t.Fatalf("run: %v, %v, want errors", err, res.Diagnostics)
			}
			var list bytes.Buffer
			if err := diag.WriteJSON(&list, res.Diagnostics); err != nil {
				t.Fatal(err)
			}
			problems := problemsOf(sn, fleet.Build{Code: res.Diagnostics.FirstErrorCode(), Diagnostics: list.Bytes()})
			if ended := len(problems.ended) > 0; ended != tc.ended {
				t.Errorf("ended %v, want %v: %v", problems.ended, tc.ended, res.Diagnostics)
			}
			for _, e := range sn.entries {
				accepted, resolved := problems.checks(e.id, func(l diag.List) string { return wording(l, false) })
				if got, want := accepted.Reason+" "+resolved.Reason, tc.want[e.id.Kind+"/"+e.id.Name]; got != want {
					t.Errorf("%s/%s has %s, want %s: %v", e.id.Kind, e.id.Name, got, want, res.Diagnostics)
				}
			}
		})
	}
}

// judged returns what judge says of an object of a set of shop, "reason:
// message" per condition.
func (r *rig) judged(b *namespaceBuild, t taken, id string) []string {
	r.t.Helper()
	j, err := b.judge(r.t.Context(), t)
	if err != nil {
		r.t.Fatal(err)
	}
	if j.of == nil {
		return nil
	}
	k, name, _ := strings.Cut(id, "/")
	var out []string
	for _, f := range j.of(t.byID[diag.ResourceID{Kind: k, Name: name}]) {
		out = append(out, textOf(f))
	}
	return out
}

func TestProgrammed(t *testing.T) {
	// The Revision of a set in prod, which has the Clusters prod-eu and
	// prod-us, and what its objects show of the way there.
	sn := snapshotOf("Route/orders")
	src := fleet.Source{Kind: fleet.SourceCRD, Name: "shop", Ref: sn.ref, Time: testTime()}
	digest := revisionOf("prod", sn.ref)
	other := fleet.Source{Kind: fleet.SourceGit, Name: "https://git.example", Ref: "1f"}
	pending := func(s string) string { return "False RolloutPending: " + s }
	const notComplete = "The Rollouts to Environment prod are not complete"
	promotion := func(state fleet.PromotionState) func(*rig) {
		return func(r *rig) {
			r.put(fleet.BucketPromotions, "1", fleet.Promotion{ID: "1", Kind: fleet.PromotionRevision, Environment: "prod", Digest: digest, Source: src, State: state})
		}
	}
	rollouts := func(states ...fleet.RolloutState) func(*rig) {
		return func(r *rig) {
			for i, c := range []string{"prod-eu", "prod-us"} {
				if i < len(states) && states[i] != "" {
					r.rollout(c, "prod", 1, src, states[i])
				}
			}
		}
	}
	for _, tc := range []struct {
		name string
		do   func(*rig)
		want string
	}{
		{"nothing yet", func(*rig) {}, pending(notComplete)},
		{"waits for staging", func(r *rig) {
			r.put(fleet.BucketEnvironments, "prod", fleet.Environment{Name: "prod", Spec: v1alpha1.EnvironmentSpec{Promotion: &v1alpha1.Promotion{From: "staging"}}})
		}, pending("The change waits until Environment staging completes it")},
		{"awaits approval", promotion(fleet.PromotionAwaitingApproval), pending("The promotion to Environment prod awaits approval")},
		{"queued", promotion(fleet.PromotionQueued), pending("The promotion to Environment prod waits for the one before it")},
		{"rejected", promotion(fleet.PromotionRejected), pending("The promotion to Environment prod was rejected")},
		{"replaced", promotion(fleet.PromotionReplaced), pending("The promotion to Environment prod gave way to a newer change")},
		{"running", promotion(fleet.PromotionRunning), pending(notComplete)},
		{"stopped before a Cluster", func(r *rig) {
			promotion(fleet.PromotionStopped)(r)
			rollouts(fleet.RolloutComplete)(r)
		}, pending("The promotion to Environment prod stopped before Cluster prod-us")},
		{"pending", rollouts(fleet.RolloutPending), pending(notComplete)},
		{"canary", rollouts(fleet.RolloutComplete, fleet.RolloutCanary), pending(notComplete)},
		{"progressing", rollouts(fleet.RolloutProgressing), pending(notComplete)},
		{"paused", rollouts(fleet.RolloutComplete, fleet.RolloutPaused), "False RolloutPaused: The Rollout of " + fleet.DisplayID(digest) + " to Cluster prod-us is paused"},
		{"rolled back", rollouts(fleet.RolloutRolledBack), "False RolledBack: The Rollout of " + fleet.DisplayID(digest) + " to Cluster prod-eu was rolled back"},
		{"failed is the worst", rollouts(fleet.RolloutRolledBack, fleet.RolloutFailed), "False RolloutFailed: The Rollout of " + fleet.DisplayID(digest) + " to Cluster prod-us failed"},
		{"refused", func(r *rig) {
			rollouts(fleet.RolloutPaused, fleet.RolloutCanary)(r)
			r.live.refuse("prod-us", "a", "RZ-CFG-052", digest)
			r.live.refuse("prod-us", "b", "RZ-CFG-047", digest)
		}, "False NodeNack: A Node of Cluster prod-us refused " + fleet.DisplayID(digest) + ": RZ-CFG-047"},
		{"refused, and nobody reports it", func(r *rig) {
			rollouts(fleet.RolloutCanary)(r)
			r.live.refuse("prod-eu", "a", "RZ-CFG-052", digest)
			r.w.o.Live = nil
		}, pending(notComplete)},
		{"another Revision refused", func(r *rig) {
			rollouts(fleet.RolloutCanary)(r)
			r.live.refuse("prod-eu", "a", "RZ-CFG-052", revisionOf("prod", "other"))
		}, pending(notComplete)},
		{"refused before it was rolled back", func(r *rig) {
			rollouts(fleet.RolloutRolledBack)(r)
			r.live.refuse("prod-eu", "a", "RZ-CFG-052", digest)
		}, "False RolledBack: The Rollout of " + fleet.DisplayID(digest) + " to Cluster prod-eu was rolled back"},
		{"complete in one Cluster", rollouts(fleet.RolloutComplete), pending(notComplete)},
		{"complete", rollouts(fleet.RolloutComplete, fleet.RolloutComplete), "True Programmed: " + programmedText},
		{"tried again", func(r *rig) {
			rollouts(fleet.RolloutFailed, fleet.RolloutComplete)(r)
			r.rollout("prod-eu", "prod", 2, src, fleet.RolloutCanary)
		}, pending(notComplete)},
		{"replaced by another Revision", func(r *rig) {
			rollouts(fleet.RolloutComplete, fleet.RolloutComplete)(r)
			r.rollout("prod-us", "prod", 2, other, fleet.RolloutComplete)
		}, "False RolledBack: Cluster prod-us went from " + fleet.DisplayID(digest) + " to " + fleet.DisplayID(revisionOf("prod", other.Ref))},
		{"another Revision under way", func(r *rig) {
			rollouts(fleet.RolloutComplete, fleet.RolloutComplete)(r)
			r.rollout("prod-us", "prod", 2, other, fleet.RolloutCanary)
		}, "True Programmed: " + programmedText},
		{"no Cluster", func(r *rig) {
			r.commit(controlstore.Delete{Bucket: fleet.BucketClusters, Key: "prod-eu"}, controlstore.Delete{Bucket: fleet.BucketClusters, Key: "prod-us"})
		}, pending("Environment prod has no Cluster")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.environment("prod")
			r.put(fleet.BucketClusters, "prod-us", fleet.Cluster{Name: "prod-us", Spec: v1alpha1.ClusterSpec{Environment: "prod"}})
			if err := r.builder.record(t.Context(), "prod", src, nil); err != nil {
				t.Fatal(err)
			}
			tc.do(r)
			b := &namespaceBuild{w: r.w, namespace: "shop", environments: []string{"prod"}}
			want := []string{"True Accepted: " + acceptedText, "True ResolvedRefs: " + resolvedText, tc.want}
			if got := r.judged(b, taken{snapshot: sn, source: src}, "Route/orders"); !slices.Equal(got, want) {
				t.Errorf("conditions\n%q\nwant\n%q", got, want)
			}
		})
	}
}

func TestConditionsOverEnvironments(t *testing.T) {
	// An object bound to several Environments shows the worst of each
	// condition, and what decides it names its Environment.
	sn := snapshotOf("Route/orders", "Route/pay")
	src := fleet.Source{Kind: fleet.SourceCRD, Name: "shop", Ref: sn.ref, Time: testTime()}
	r := newRig(t)
	b := &namespaceBuild{w: r.w, namespace: "shop", environments: []string{"dev", "prod", "staging"}}
	set := taken{snapshot: sn, source: src}
	undefined := func(typ string) string { return typ + " Environment dev is not defined" }
	if got, want := r.judged(b, set, "Route/orders"), []string{undefined("Unknown NotChecked:"), undefined("Unknown NotChecked:"), undefined("False RolloutPending:")}; !slices.Equal(got, want) {
		t.Errorf("conditions without a definition\n%q\nwant\n%q", got, want)
	}

	r.environment("dev", "prod", "staging")
	if got := r.judged(b, set, "Route/orders"); got != nil {
		t.Errorf("conditions before the first build %q, want none", got)
	}
	for _, e := range []string{"dev", "prod"} {
		if err := r.builder.record(t.Context(), e, src, nil); err != nil {
			t.Fatal(err)
		}
		r.rollout(e+"-eu", e, 1, src, fleet.RolloutComplete)
	}
	if got := r.judged(b, set, "Route/orders"); got != nil {
		t.Errorf("conditions before the last build %q, want none", got)
	}

	// A build that cannot be had leaves the other two conditions alone.
	failed := set
	failed.failed = true
	if got, want := r.judged(b, failed, "Route/orders"), []string{"False RolloutPending: The Revision for Environment staging could not be built yet, Ruralz Control tries again"}; !slices.Equal(got, want) {
		t.Errorf("conditions while a build cannot be had\n%q\nwant\n%q", got, want)
	}

	if err := r.builder.record(t.Context(), "staging", src, diag.List{{
		Code: "RZ-CFG-009", Severity: diag.SeverityError, Resource: &diag.ResourceID{Kind: "Route", Name: "pay"}, Message: "no Upstream",
	}}); err != nil {
		t.Fatal(err)
	}
	blocked := "False RolloutPending: Environment staging keeps its Revision, the objects have errors: Route/pay: RZ-CFG-009: no Upstream"
	if got, want := r.judged(b, set, "Route/orders"), []string{"True Accepted: " + acceptedText, "True ResolvedRefs: " + resolvedText, blocked}; !slices.Equal(got, want) {
		t.Errorf("conditions of a sound object\n%q\nwant\n%q", got, want)
	}
	if got, want := r.judged(b, set, "Route/pay"), []string{"True Accepted: " + acceptedText, "False RefNotFound: Environment staging: RZ-CFG-009: no Upstream", blocked}; !slices.Equal(got, want) {
		t.Errorf("conditions of the broken object\n%q\nwant\n%q", got, want)
	}
}

func TestProgrammedStaysForWhatDidNotChange(t *testing.T) {
	// An object a Cluster serves as it is stays Programmed over later
	// changes of others, whatever becomes of them.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.api.put(v1alpha1.KindRoute, "shop", "pay", `{}`, "kubectl")
	r.lead()
	first := r.builds(1)[0].Source
	r.rollout("staging-eu", "staging", 1, first, fleet.RolloutComplete)
	programmed := func(name string) string {
		s, _, _ := strings.Cut(r.api.condition(v1alpha1.KindRoute, "shop", name, typeProgrammed), ":")
		return s
	}
	is := func(name, want string) {
		t.Helper()
		r.until(name+" to be "+want, func() bool { return programmed(name) == want })
	}
	is("orders", "True Programmed")
	is("pay", "True Programmed")

	// Even one changed in the second the last set was taken from.
	r.api.edit(v1alpha1.KindRoute, "shop", "pay", func(o *kube.Object) {
		o.Spec, o.Changes = []byte(`{"n":1}`), []kube.Change{{Manager: "kubectl", Time: first.Time}}
	})
	second := r.builds(2)[1].Source
	is("pay", "False RolloutPending")
	if got := programmed("orders"); got != "True Programmed" {
		t.Errorf("the unchanged object is %s, want True", got)
	}
	r.rollout("staging-eu", "staging", 2, second, fleet.RolloutFailed)
	is("pay", "False RolloutFailed")

	// A new leader knows the sets before it by their times alone.
	r.unlead()
	r.w = r.watcher()
	r.clk.Advance(time.Minute)
	r.api.put(v1alpha1.KindRoute, "shop", "pay", `{"n":2}`, "kubectl")
	r.builder.invalid = func(string, Change) diag.List {
		return diag.List{{Code: "RZ-CFG-005", Severity: diag.SeverityError, Resource: &diag.ResourceID{Kind: "Route", Name: "pay"}, Message: "no"}}
	}
	r.lead()
	r.builds(3)
	is("pay", "False RolloutPending")
	if got := programmed("orders"); got != "True Programmed" {
		t.Errorf("the unchanged object is %s after a failed build, want True", got)
	}
}

func TestWriteOnlyWhatDiffers(t *testing.T) {
	now := testTime().Add(1500 * time.Millisecond)
	old := testTime().Add(-time.Hour)
	has := func(typ string, status kube.ConditionStatus, reason, message string, generation int64) kube.Condition {
		return kube.Condition{Type: typ, Status: status, Reason: reason, Message: message, Generation: generation, Since: old}
	}
	accepted := has(typeAccepted, kube.ConditionTrue, typeAccepted, acceptedText, 3)
	foreign := has("Ready", kube.ConditionTrue, "Ready", "", 1)
	for _, tc := range []struct {
		name  string
		has   []kube.Condition
		found []fleet.Condition
		want  []kube.Condition
	}{
		{"none yet", nil, []fleet.Condition{holding(typeAccepted, acceptedText)}, []kube.Condition{
			{Type: typeAccepted, Status: kube.ConditionTrue, Reason: typeAccepted, Message: acceptedText, Generation: 3, Since: testTime().Add(time.Second)},
		}},
		{"the same", []kube.Condition{foreign, accepted}, []fleet.Condition{holding(typeAccepted, acceptedText)}, nil},
		{"nothing to say", []kube.Condition{accepted}, nil, nil},
		{"another message", []kube.Condition{accepted}, []fleet.Condition{holding(typeAccepted, "still")}, []kube.Condition{has(typeAccepted, kube.ConditionTrue, typeAccepted, "still", 3)}},
		{"another generation", []kube.Condition{has(typeAccepted, kube.ConditionTrue, typeAccepted, acceptedText, 2)}, []fleet.Condition{holding(typeAccepted, acceptedText)}, []kube.Condition{accepted}},
		{"another status moves the time", []kube.Condition{accepted}, []fleet.Condition{failing(typeAccepted, fleet.ReasonInvalidSpec, "no")}, []kube.Condition{
			{Type: typeAccepted, Status: kube.ConditionFalse, Reason: fleet.ReasonInvalidSpec, Message: "no", Generation: 3, Since: testTime().Add(time.Second)},
		}},
		{"what is not said is carried along", []kube.Condition{accepted}, []fleet.Condition{failing(typeProgrammed, fleet.ReasonRolloutPending, "soon")}, []kube.Condition{
			accepted, {Type: typeProgrammed, Status: kube.ConditionFalse, Reason: fleet.ReasonRolloutPending, Message: "soon", Generation: 3, Since: testTime().Add(time.Second)},
		}},
		{"a long message", []kube.Condition{accepted}, []fleet.Condition{holding(typeAccepted, strings.Repeat("é", MaxMessage))}, []kube.Condition{
			has(typeAccepted, kube.ConditionTrue, typeAccepted, strings.Repeat("é", (MaxMessage-4)/2)+" ...", 3),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &entry{obj: kube.Object{Generation: 3, Conditions: tc.has}}
			if got := e.conditions(tc.found, now); !slices.Equal(got, tc.want) {
				t.Errorf("conditions\n%+v\nwant\n%+v", got, tc.want)
			}
		})
	}
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// kubernetes is the cluster that holds the objects of a test's CRD
// sources: its API server, on the harness's clock, and the service account
// of the replicas' Pods with the rights the Helm chart grants it.
type kubernetes struct {
	*kubeapi.Server
	h   *harness
	pod string
}

// inKubernetes has the replicas made from now on run in a cluster that serves
// the kinds.
func (h *harness) inKubernetes() *kubernetes {
	h.t.Helper()
	return h.in(kubeapi.Options{Kinds: kubeapi.RuralzKinds()})
}

// in has the replicas made from now on run in the cluster of o, whose clock is
// theirs; rules are rights of their service account beside those to read the
// objects and to write their status.
func (h *harness) in(o kubeapi.Options, rules ...kubeapi.Rule) *kubernetes {
	h.t.Helper()
	o.Now = h.clk.Now
	s, err := kubeapi.New(o)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(s.Close)
	for _, k := range kubeapi.RuralzKinds() {
		rules = append(rules, kubeapi.Rule{Resource: k.Plural, Verbs: []string{"list", "watch"}}, kubeapi.Rule{Resource: k.Plural + "/status", Verbs: []string{"patch"}})
	}
	h.pods = &kubernetes{Server: s, h: h, pod: h.t.TempDir()}
	if err := s.Account("ruralz-control", rules...).WriteFiles(h.pods.pod); err != nil {
		h.t.Fatal(err)
	}
	return h.pods
}

// host makes n's replica run in a Pod of the cluster.
func (k *kubernetes) host(n *node) {
	maps.Copy(n.env, k.Env())
	n.pod = k.pod
}

// apply creates or changes objects as a client does, each "KIND NAME SPEC", in
// ruralz.io/v1alpha1.
func (k *kubernetes) apply(manager, namespace string, objects ...string) {
	k.h.t.Helper()
	k.applyIn("ruralz.io/v1alpha1", manager, namespace, objects...)
}

// applyIn is apply in another apiVersion.
func (k *kubernetes) applyIn(apiVersion, manager, namespace string, objects ...string) {
	k.h.t.Helper()
	for _, o := range objects {
		kind, rest, _ := strings.Cut(o, " ")
		name, spec, _ := strings.Cut(rest, " ")
		text := `{"apiVersion":"` + apiVersion + `","kind":"` + kind + `","metadata":{"name":"` + name + `"},"spec":` + spec + `}`
		if err := k.Apply(manager, namespace, text); err != nil {
			k.h.t.Fatalf("%s: %v", o, err)
		}
	}
}

// says returns what a condition of an object says, "" for none: its status
// and reason, and why when it is not True.
func (k *kubernetes) says(plural, namespace, name, typ string) string {
	o, _ := k.Custom(plural, namespace, name)
	b, err := json.Marshal(o["status"])
	if err != nil {
		k.h.t.Fatal(err)
	}
	var status struct {
		Conditions []struct{ Type, Status, Reason, Message string }
	}
	if err := json.Unmarshal(b, &status); err != nil {
		k.h.t.Fatal(err)
	}
	for _, c := range status.Conditions {
		switch {
		case c.Type != typ:
		case c.Status == "True":
			return c.Status + " " + c.Reason
		default:
			return c.Status + " " + c.Reason + ": " + c.Message
		}
	}
	return ""
}

// tells waits until a condition of an object says want, or, with a colon at
// its end, says why after it.
func (k *kubernetes) tells(plural, namespace, name, typ, want string) {
	k.h.t.Helper()
	k.h.reads("the "+typ+" of "+plural+"/"+name, want, func() string {
		got := k.says(plural, namespace, name, typ)
		if strings.HasSuffix(want, ":") && strings.HasPrefix(got, want) {
			return want
		}
		return got
	})
}

// soon waits for cond while the replicas' clock moves a second a look.
func (h *harness) soon(what string, cond func() bool) {
	h.t.Helper()
	waitFor(h.t, what, func() bool {
		h.walk(time.Second)
		return cond()
	})
}

// reads waits as soon does until what reads as want.
func (h *harness) reads(what, want string, read func() string) {
	h.t.Helper()
	got := ""
	for deadline := time.Now().Add(waitBound); ; pause() {
		h.walk(time.Second)
		if got = read(); got == want {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("%s is %q, want %q", what, got, want)
		}
	}
}

// The objects of a shop in two Environments and what binds their namespace.
const (
	crdSettings = "crd:\n  controlKinds: true\n  bindings:\n    - {namespace: shop, environment: staging}\n    - {namespace: shop, environment: prod}\n"

	stagingObject  = `Environment staging {"variables":{"ORDERS_ADDR":"orders.staging:80"}}`
	prodObject     = `Environment prod {"promotion":{"from":"staging","requireApproval":true},"variables":{"ORDERS_ADDR":"orders.prod:80"}}`
	upstreamObject = `Upstream orders {"protocol":"http","endpoints":[{"address":"${ORDERS_ADDR}"}]}`
	gatewayObject  = `Gateway shop {"listeners":[{"name":"web","protocol":"http","port":8080}]}`
	routeObject    = `Route orders {"timeout":"3s","match":{"path":{"prefix":"/orders"}},"upstreams":[{"name":"orders"}]}`
)

// opened applies what the shop is.
func (k *kubernetes) opened() {
	k.h.t.Helper()
	k.apply("argocd", "", stagingObject, prodObject, `Cluster staging-1 {"environment":"staging"}`, `Cluster prod-1 {"environment":"prod"}`)
	k.apply("kubectl", "shop", gatewayObject, upstreamObject, routeObject)
}

// environment returns a definition in force, zero for none.
func (n *node) environment(name string) fleet.Environment {
	n.h.t.Helper()
	var env fleet.Environment
	var err error
	if viewErr := n.r.store.View(func(v controlstore.View) {
		env, _, _, err = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name)
	}); viewErr != nil || err != nil {
		n.h.t.Fatal(viewErr, err)
	}
	return env
}

// edit changes a text of the replica's configuration file.
func (n *node) edit(from, to string) {
	n.h.t.Helper()
	b, err := os.ReadFile(n.cfgFile)
	if err != nil {
		n.h.t.Fatal(err)
	}
	if !strings.Contains(string(b), from) {
		n.h.t.Fatalf("the configuration has no %q:\n%s", from, b)
	}
	if err := os.WriteFile(n.cfgFile, []byte(strings.Replace(string(b), from, to, 1)), 0o600); err != nil { //nolint:gosec // G703: a file under t.TempDir.
		n.h.t.Fatal(err)
	}
}

// buildsOf returns an Environment's builds, newest first.
func (n *node) buildsOf(environment string) []fleet.Build {
	n.h.t.Helper()
	var out []fleet.Build
	var err error
	if viewErr := n.r.store.View(func(v controlstore.View) { out, err = fleet.Builds(v, environment) }); viewErr != nil || err != nil {
		n.h.t.Fatal(viewErr, err)
	}
	return out
}

// TestCRDNamespaceBuilds: the leader takes what Environment and Cluster
// objects define and the objects of a bound namespace from the API server of
// its Pod's cluster, with the rights the chart grants, builds, signs and
// records a Revision for each Environment, promotes it by the gates the
// objects set, audits each change, tells every object how it stands, and
// lets go of the namespace once a reload unbinds it.
func TestCRDNamespaceBuilds(t *testing.T) {
	h := newHarness(t)
	k := h.inKubernetes()
	k.opened()
	n := h.trustedServe(crdSettings)
	h.soon("the builds", func() bool { return lastBuild(n, "staging").ID != "" && lastBuild(n, "prod").ID != "" })
	staging, prod := lastBuild(n, "staging"), lastBuild(n, "prod")
	if !staging.Succeeded() || !prod.Succeeded() || staging.Digest == prod.Digest {
		t.Fatalf("the namespace gave %+v and %+v, want a Revision per Environment", staging, prod)
	}
	for _, b := range []fleet.Build{staging, prod} {
		if b.Source.Kind != fleet.SourceCRD || b.Source.Name != "shop" || b.Source.Ref != staging.Source.Ref || authorsOf(b) != "kubectl argocd" {
			t.Errorf("%s builds from %+v, want namespace shop changed by kubectl, and argocd for its definition", b.Environment, b.Source)
		}
		if !n.hasAudit(audit.ActionRevisionRecorded, b.Digest.String()) {
			t.Errorf("no %s entry of %s", audit.ActionRevisionRecorded, b.Digest)
		}
		if err := n.r.store.View(func(v controlstore.View) {
			rec, ok := v.Revision(b.Environment, b.Digest)
			meta, err := fleet.MetaOf(rec)
			if !ok || err != nil || meta.Source.Change() != b.Source.Change() {
				t.Errorf("the Revision of %s is recorded as %+v, %v", b.Environment, meta, err)
			}
			if _, ok, err := fleet.SignatureOf(v, b.Environment, b.Digest); !ok || err != nil {
				t.Errorf("the Revision of %s is signed: %t, %v", b.Environment, ok, err)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !n.hasAudit(audit.ActionCRDChanged, staging.Source.Ref) || !n.hasAudit(audit.ActionDefinitionChanged, "") {
		t.Errorf("no %s entry of %s, or none of %s", audit.ActionCRDChanged, staging.Source.Ref, audit.ActionDefinitionChanged)
	}
	k.tells("routes", "shop", "orders", "Accepted", "True Accepted")
	k.tells("upstreams", "shop", "orders", "ResolvedRefs", "True ResolvedRefs")
	k.tells("clusters", "", "prod-1", "Programmed", "True Programmed")
	// staging takes the change at once, prod after it and two approvals:
	// nothing verifies who made it.
	b := h.bootstrap(t, n)
	h.reads("the list of promotions", "revision prod awaiting-approval 2, revision staging complete 0", func() string { return b.promoted(t) })
	k.tells("gateways", "shop", "shop", "Programmed", "False RolloutPending:")
	if !strings.Contains(n.out.String(), `"component":"crd"`) {
		t.Error("the log has no record of component crd")
	}
	h.soon("a watch per kind", func() bool { return k.Watches() == 10 })
	for _, r := range k.Requests() {
		if r.Resource == kubeapi.Definitions || r.Resource == kubeapi.Discovery {
			// A release that serves two apiVersions looks at the definitions for
			// its conversion webhook, and the chart grants that right together
			// with the webhook, which these replicas have none of. What the API
			// server serves, any account may ask, and it does not serve both.
			continue
		}
		// The clock of the tests may end a status write, and it is tried again:
		// one the API server had taken already then meets the version it made.
		again := r.Verb == "patch" && (r.Status == 0 || r.Status == http.StatusConflict)
		if r.Status != http.StatusOK && !again || !strings.HasPrefix(r.UserAgent, kubeAgent) || r.Account != "ruralz-control" {
			t.Errorf("request %+v, want every one of ruralz-control answered", r)
		}
	}

	n.edit(crdSettings, "crd:\n  controlKinds: true\n")
	h.soon("the watches of the namespace to end", func() bool { return k.Watches() == 2 })
}

// authorsOf returns a build's authors, none of which a CRD source verifies.
func authorsOf(b fleet.Build) string {
	var out []string
	for _, a := range b.Source.Authors {
		out = append(out, a.Name)
		if a.Verified {
			out = append(out, "(verified)")
		}
	}
	return strings.Join(out, " ")
}

// promotion is what tests read of a promotion.
type promotion struct {
	ID, Kind, Environment, State, Reason string
	Needs                                int
	Changes                              []struct {
		Name    string
		Relaxes []string
	}
}

// promotions lists the promotions, newest first.
func (b *bootstrapped) promotions(t *testing.T) []promotion {
	t.Helper()
	var out struct{ Promotions []promotion }
	rep := b.c.call(http.MethodGet, "/api/v1/promotions", nil, bearer(b.adminToken))
	if rep.status != http.StatusOK {
		t.Fatalf("the promotions = %d %s", rep.status, rep.body)
	}
	rep.json(t, &out)
	return out.Promotions
}

// promoted returns the promotions of Revisions, newest first, each "revision
// ENVIRONMENT STATE APPROVALS".
func (b *bootstrapped) promoted(t *testing.T) string {
	t.Helper()
	var out []string
	for _, p := range b.promotions(t) {
		if p.Kind == "revision" {
			out = append(out, fmt.Sprint(p.Kind, " ", p.Environment, " ", p.State, " ", p.Needs))
		}
	}
	return strings.Join(out, ", ")
}

// TestCRDFailedValidation: a namespace whose Bundle does not validate is a
// failed build of each Environment and no Revision. The object at fault says
// why and the others that they stand; the next change builds again.
func TestCRDFailedValidation(t *testing.T) {
	h := newHarness(t)
	k := h.inKubernetes()
	k.opened()
	k.apply("kubectl", "shop", strings.Replace(routeObject, `"upstreams":[{"name":"orders"}]`, `"upstreams":[{"name":"order"}]`, 1))
	n := h.trustedServe(crdSettings)
	h.soon("the failed builds", func() bool { return lastBuild(n, "staging").ID != "" && lastBuild(n, "prod").ID != "" })
	staging := lastBuild(n, "staging")
	if b := lastBuild(n, "prod"); staging.Code != "RZ-CFG-009" || staging.Retry || b.Code != "RZ-CFG-009" || b.Retry {
		t.Errorf("the namespace gave %+v and %+v, want RZ-CFG-009 for both", staging, b)
	}
	k.tells("routes", "shop", "orders", "ResolvedRefs", "False RefNotFound: Environment prod: RZ-CFG-009 at spec.upstreams[name=order].name:")
	k.tells("routes", "shop", "orders", "Accepted", "True Accepted")
	k.tells("upstreams", "shop", "orders", "Accepted", "True Accepted")
	h.soon("the metric", func() bool {
		_, m := n.admin(t, "/metrics", true)
		return strings.Contains(m, `ruralz_control_build_failures_total{code="RZ-CFG-009",environment="staging"} 1`)
	})
	k.apply("kubectl", "shop", routeObject)
	h.soon("the Revisions", func() bool { return lastBuild(n, "staging").Succeeded() && lastBuild(n, "prod").Succeeded() })
	k.tells("routes", "shop", "orders", "ResolvedRefs", "True ResolvedRefs")
	if got := len(n.buildsOf("staging")); got != 2 {
		t.Errorf("staging has %d builds, want the failed one and the Revision", got)
	}
}

// pluginRegistry is a registry that serves the Plugin of image, which its
// key signed, unless it is down.
type pluginRegistry struct {
	*ociregistry.Server
	image, settings string
}

// pluginRegistry starts the registry the harness's replicas pull from.
func (h *harness) pluginRegistry() *pluginRegistry {
	h.t.Helper()
	reg := ociregistry.Start(h.t, ociregistry.Options{})
	repo, err := signing.NewRepository(signing.Reference{Registry: reg.Host(), Repository: "acme/deny"}, signing.RegistryOptions{RootCAs: reg.RootCAs()})
	if err != nil {
		h.t.Fatal(err)
	}
	key := signingtest.NewKey(h.t)
	policy, err := json.Marshal(map[string]any{"keys": []string{string(key.PublicKeyPEM(h.t))}})
	if err != nil {
		h.t.Fatal(err)
	}
	g := pluginhosttest.NewGuest("response_send")
	g.Phase("rz_on_request_headers", nil, pluginhosttest.Check(g.Call("response_send", pluginhosttest.I32Const(403), g.Str("denied")), 0), pluginhosttest.I32Const(1))
	h.registryCAs = reg.RootCAs()
	return &pluginRegistry{
		Server:   reg,
		image:    reg.Host() + "/acme/deny:1.0@" + pluginartifact.Push(h.t.Context(), h.t, repo, g.Encode(), pluginartifact.Options{Sign: key}).Digest.String(),
		settings: "registries: [{host: \"" + reg.Host() + "\"}]\npluginTrustPolicy: " + string(policy) + "\n",
	}
}

// object is the Plugin object of the registry's image.
func (r *pluginRegistry) object() string {
	return `Plugin deny {"image":"` + r.image + `","abi":"ruralz.plugin.v1","phases":["onRequestHeaders"],"capabilities":["response.send"]}`
}

// TestCRDArtifactComesBack: a Plugin the registry does not serve fails the
// builds, which are recorded once and asked for again; its object names what
// is missing. Once it is served, the same object set gets its Revisions.
func TestCRDArtifactComesBack(t *testing.T) {
	h := newHarness(t)
	k := h.inKubernetes()
	reg := h.pluginRegistry()
	reg.Intercept(func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusNotFound)
		return true
	})
	k.opened()
	k.apply("kubectl", "shop", reg.object())
	n := h.trustedServe(reg.settings + crdSettings)
	h.soon("the failed builds", func() bool { return lastBuild(n, "staging").ID != "" && lastBuild(n, "prod").ID != "" })
	failed := lastBuild(n, "staging")
	if failed.Code != "RZ-CFG-028" || !failed.Retry {
		t.Fatalf("staging's build is %+v, want RZ-CFG-028, to be tried again", failed)
	}
	k.tells("plugins", "shop", "deny", "ResolvedRefs", "False RefNotFound: Environment prod: RZ-CFG-028 at spec.image:")
	asked := len(reg.Requests())
	h.soon("more tries", func() bool { return len(reg.Requests()) > asked+10 })
	if got := len(n.buildsOf("staging")); got != 1 {
		t.Errorf("staging has %d builds, want the same failure recorded once", got)
	}
	reg.Intercept(nil)
	h.soon("the Revisions", func() bool { return lastBuild(n, "staging").Succeeded() && lastBuild(n, "prod").Succeeded() })
	if b := lastBuild(n, "staging"); b.Source.Ref != failed.Source.Ref {
		t.Errorf("the Revision is of object set %s, want that of the failed build, %s", b.Source.Ref, failed.Source.Ref)
	}
	k.tells("plugins", "shop", "deny", "ResolvedRefs", "True ResolvedRefs")
}

// TestCRDDefinitions: an Environment object that relaxes no gate is in force
// at once, and what it changes builds again from the same object set. One
// that relaxes a gate waits for the approval of two others than its authors,
// whom nothing verifies, and says so.
func TestCRDDefinitions(t *testing.T) {
	h := newHarness(t)
	k := h.inKubernetes()
	k.opened()
	n := h.trustedServe(crdSettings)
	b := h.bootstrap(t, n)
	h.reads("the list of promotions", "revision prod awaiting-approval 2, revision staging complete 0", func() string { return b.promoted(t) })
	first, prod := lastBuild(n, "staging"), len(n.buildsOf("prod"))

	k.apply("helm", "", strings.Replace(stagingObject, "orders.staging:80", "orders.staging:81", 1))
	h.soon("a build with the new address", func() bool { return lastBuild(n, "staging").ID != first.ID })
	if again := lastBuild(n, "staging"); !again.Succeeded() || again.Digest == first.Digest || again.Source.Ref != first.Source.Ref || authorsOf(again) != "kubectl helm" {
		t.Errorf("the changed variable gave %+v, want another Revision of the same objects by helm too", again)
	}
	if got := len(n.buildsOf("prod")); got != prod {
		t.Errorf("prod has %d builds, want %d: its definition did not change", got, prod)
	}

	k.apply("helm", "", strings.Replace(prodObject, `,"requireApproval":true`, "", 1))
	var waits promotion
	h.soon("a promotion of the definition", func() bool {
		for _, p := range b.promotions(t) {
			if p.Kind == "definitions" {
				waits = p
			}
		}
		return waits.ID != ""
	})
	if len(waits.Changes) != 1 || waits.Changes[0].Name != "prod" || !slices.Equal(waits.Changes[0].Relaxes, []string{"spec.promotion.requireApproval"}) || waits.State != "awaiting-approval" || waits.Needs != 2 {
		t.Errorf("the promotion is %+v, want the relaxed requireApproval of prod to wait for two approvals", waits)
	}
	k.tells("environments", "", "prod", "Programmed", "False RolloutPending:")
	k.tells("environments", "", "prod", "Accepted", "True Accepted")
	for i, name := range []string{"ana", "ben"} {
		if env := n.environment("prod"); !gated(env) {
			t.Fatalf("with %d approvals prod is %+v, want the definition before", i, env.Spec)
		}
		approver := h.operator(t, b, name, access.RoleApprover)
		if rep := b.c.call(http.MethodPost, "/api/v1/promotions/"+waits.ID+"/approve", map[string]any{}, approver.stepUp(t)); rep.status != http.StatusOK {
			t.Fatalf("the approval of %s = %d %s", name, rep.status, rep.body)
		}
	}
	h.soon("the definition", func() bool {
		env := n.environment("prod")
		return env.Spec.Promotion != nil && !gated(env)
	})
	k.tells("environments", "", "prod", "Programmed", "True Programmed")
}

// gated reports whether an Environment requires approval.
func gated(env fleet.Environment) bool {
	p := env.Spec.Promotion
	return p != nil && p.RequireApproval != nil && *p.RequireApproval
}

// TestCRDNameOfTheGitSource: control/ and the control kinds define side by
// side, each may name what the other defines, and no name is both's: the
// object of a name that control/ defines is refused alone, and a commit that
// defines the name of an object applies nothing. Each source builds the
// Environments bound to it and no other.
func TestCRDNameOfTheGitSource(t *testing.T) {
	remote := gitserver.Start(t, gitserver.Options{User: "ci", Token: "t0ken"})
	repo := remote.Create("shop")
	first := repo.Commit(t, "main", gitserver.Commit{
		Files: gitserver.Text(map[string]string{"control/environments.yaml": gitEnvironments, "bundle/ruralz.yaml": gitBundle}), Message: "Open the shop",
	})
	h := newHarness(t)
	k := h.inKubernetes()
	k.apply("argocd", "", stagingObject)
	k.apply("kubectl", "shop", gatewayObject, upstreamObject, routeObject)
	n := h.trustedServe("git: {url: \"" + remote.URL("shop") + "\", credentialsFile: " + remote.CredentialsFile(t) + ", caFile: " + remote.CAFile(t) + "}\n" +
		"crd:\n  controlKinds: true\n  bindings:\n    - {namespace: shop, environment: staging}\n")
	b := h.bootstrap(t, n)
	h.soon("a build of each source", func() bool { return lastBuild(n, "staging").ID != "" && lastBuild(n, "prod").ID != "" })
	if s, p := lastBuild(n, "staging"), lastBuild(n, "prod"); !s.Succeeded() || s.Source.Kind != fleet.SourceCRD || !p.Succeeded() || p.Source.Kind != fleet.SourceGit || p.Source.Ref != first {
		t.Fatalf("staging builds from %s, prod from %s, want the namespace and the commit", s.Source.Describe(), p.Source.Describe())
	}

	k.apply("argocd", "", `Environment prod {"variables":{"ORDERS_ADDR":"orders.elsewhere:80"}}`, `Cluster prod-2 {"environment":"prod"}`)
	k.tells("environments", "", "prod", "Accepted", "False InvalidSpec: Another source, of kind git, defines this Environment")
	k.tells("clusters", "", "prod-2", "Programmed", "True Programmed")
	stands := func() string {
		var out struct {
			Definitions []struct{ Kind, Code string }
		}
		n.client(t).call(http.MethodGet, "/api/v1/sources", nil, bearer(b.adminToken)).json(t, &out)
		return fmt.Sprint(out.Definitions)
	}
	if got := stands(); got != "[{git } {crd }]" {
		t.Errorf("the definitions stand as %s, want those of both sources in force", got)
	}

	second := repo.Commit(t, "main", gitserver.Commit{
		Files: gitserver.Text(map[string]string{"control/more.yaml": "apiVersion: ruralz/v1beta1\nkind: Environment\nmetadata: {name: staging}\nspec: {}\n"}), Message: "Take staging",
	})
	h.reads("the state of the definitions", "[{git RZ-CFG-008} {crd }]", stands)
	h.soon("the build of the commit", func() bool { return lastBuild(n, "prod").Source.Ref == second })
	for name, want := range map[string]struct {
		kind    fleet.SourceKind
		address string
	}{"staging": {fleet.SourceCRD, "orders.staging:80"}, "prod": {fleet.SourceGit, "orders.prod:80"}} {
		env := n.environment(name)
		if env.Source.Kind != want.kind || env.Spec.Variables["ORDERS_ADDR"] != want.address {
			t.Errorf("%s is %+v, want what its source defined first", name, env)
		}
		for _, b := range n.buildsOf(name) {
			if b.Source.Kind != want.kind {
				t.Errorf("%s has a build of %s, want none", name, b.Source.Describe())
			}
		}
	}
}

// TestCRDLeaderChange: a leader that goes while it builds an object set
// leaves it to the next one, which finds the set taken and audited already,
// makes the builds that are missing and writes the conditions, and nothing
// follows the objects twice.
func TestCRDLeaderChange(t *testing.T) {
	h := newGroup(t)
	k := h.inKubernetes()
	reg := h.pluginRegistry()
	first := h.trustedServe(reg.settings + crdSettings)
	b, err := os.ReadFile(first.cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	_, settings, _ := strings.Cut(string(b), "\n")
	second := h.joined(t, first, settings)
	h.soon("the first leader's watches", func() bool { return k.Watches() == 10 })

	// The registry holds the leader's build until the other one leads.
	fetching, leads := make(chan struct{}, 1), make(chan struct{})
	reg.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		select {
		case fetching <- struct{}{}:
		default:
		}
		select {
		case <-leads:
		case <-r.Context().Done():
		}
		return false
	})
	k.opened()
	k.apply("kubectl", "shop", reg.object())
	h.soon("the build to fetch", func() bool {
		select {
		case <-fetching:
			return true
		default:
			return false
		}
	})
	if err := first.r.store.TransferLeadership(t.Context(), controlstore.ServerID(first.r.id)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the second replica to lead", second.leads)
	if got := len(second.buildsOf("staging")) + len(second.buildsOf("prod")); got != 0 {
		t.Errorf("%d builds are recorded before one could be had", got)
	}
	taken := countAudit(second, audit.ActionCRDChanged)
	close(leads)
	h.soon("the Revisions", func() bool { return lastBuild(second, "staging").Succeeded() && lastBuild(second, "prod").Succeeded() })
	k.tells("plugins", "shop", "deny", "ResolvedRefs", "True ResolvedRefs")
	h.soon("the watches of the second leader alone", func() bool { return k.Watches() == 10 })
	if got := countAudit(second, audit.ActionCRDChanged); got != taken {
		t.Errorf("the next leader audited %d changes again", got-taken)
	}
	for _, environment := range []string{"staging", "prod"} {
		if got := len(second.buildsOf(environment)); got != 1 {
			t.Errorf("%s has %d builds, want one", environment, got)
		}
	}
}

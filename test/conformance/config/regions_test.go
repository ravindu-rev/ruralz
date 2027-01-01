// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	controlconfig "github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/definition"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/gitops"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The Quota patterns of several Regions as configuration
// (docs/architecture/11-scalability-and-distributed-state.md "Regional
// versus global quotas"): what the Bundle of a divided Quota holds for each
// Region, which shares are valid, how the Revision of one Region leaves that
// of the other alone, and what pins a tenant to its home Region. The shares
// that are refused are the negative fixtures RZ-CFG-005-share-* and
// RZ-CFG-010-share-missing. What a State Store counts per Region is tested by
// internal/filter/quota and test/integration/statestore.

// dividedSection is the section of scalabilityDoc that shows the example.
const dividedSection = "### Divided Quota example Bundle"

// The Environments of a divided Quota, one for each Region.
const (
	envEU = "prod-eu"
	envUS = "prod-us"
)

// dividedEnvironments is the environments file of the example, by its path
// below examples/.
func dividedEnvironments() string { return exampleControl(dividedQuotaBundle) + "/" + environmentsName }

// dividedRun returns the run of the divided Quota Bundle of the examples tree
// dir for env.
func dividedRun(dir, env string) run {
	return run{
		bundle:       filepath.Join(dir, filepath.FromSlash(dividedQuotaBundle)),
		environments: filepath.Join(dir, filepath.FromSlash(dividedEnvironments())), env: env,
	}
}

// quotaLimit returns the path of the limit of the quota name of a Consumer.
func quotaLimit(name string) diag.Path {
	return diag.Path{diag.Field("spec"), diag.Field("quotas"), diag.Keyed("name", name), diag.Field("limit")}
}

// TestDividedQuotaRenders renders the divided Quota for both Regions, each an
// Environment: the shares add up to the allowance of the partner, the quota in
// tokens is the same in both, since each quota has a pattern of its own, the
// one overlay applies to both, and each Region has a Revision of its own.
func TestDividedQuotaRenders(t *testing.T) {
	s := mustSuite(t)
	renders := exampleRenders(t, s, dividedQuotaBundle)
	if got := sortedKeys(renders); !slices.Equal(got, []string{envEU, envUS}) {
		t.Fatalf("renders = %q, want one for each Region and none without --env", got)
	}
	const allowance = 1_000_000
	shares, sum := map[string]string{envEU: "600000", envUS: "400000"}, 0
	f := diag.Field
	for _, env := range sortedKeys(renders) {
		res := renders[env]
		for _, c := range []struct {
			kind       v1alpha1.Kind
			name       string
			path       diag.Path
			what, want string
		}{
			{v1alpha1.KindConsumer, "partner-acme", quotaLimit("daily-requests"), "the share", shares[env]},
			{v1alpha1.KindConsumer, "partner-acme", quotaLimit("daily-tokens"), "the quota in tokens", "2000000"},
			{v1alpha1.KindUpstream, "orders", diag.Path{f("spec"), f("retries"), f("attempts")}, "the attempts of the overlay", "3"},
			{v1alpha1.KindUpstream, "orders", diag.Path{f("spec"), f("retries"), f("perTryTimeout")}, "the timeout that the overlay keeps", "1s"},
			{v1alpha1.KindUpstream, "orders", diag.Path{f("spec"), f("circuitBreaker"), f("consecutiveFailures")}, "the failures of the overlay", "10"},
		} {
			if got := nodeAt(t, res, c.kind, c.name, c.path...); got != c.want {
				t.Errorf("%s: %s is %s, want %s", env, c.what, got, c.want)
			}
		}
		share, err := strconv.Atoi(nodeAt(t, res, v1alpha1.KindConsumer, "partner-acme", quotaLimit("daily-requests")...))
		if err != nil {
			t.Fatal(err)
		}
		sum += share
		// Both Routes of the partner charge the share, after its key is known.
		for _, route := range []string{"partner-orders", "support-chat"} {
			var charged []string
			for _, r := range chainRows(t, s, res, route) {
				if r[0] == "onRequestHeaders" {
					charged = append(charged, r[2])
				}
			}
			if want := []string{"apikey-partner", "quota-partner-daily"}; !slices.Equal(charged, want) {
				t.Errorf("%s: Route %s runs %q before the body, want %q", env, route, charged, want)
			}
		}
	}
	if sum != allowance {
		t.Errorf("the shares add up to %d, want the allowance of %d", sum, allowance)
	}
	distinctRevisions(t, renders)
}

// TestDividedQuotaDiff runs the command with which the document compares the
// two Environments: it prints the text of the document, and in its JSON form
// the one field that differs is the share, so no Filter Chain does.
func TestDividedQuotaDiff(t *testing.T) {
	s := mustSuite(t)
	var line, want string
	for _, b := range fencedBlocks(docSection(t, s, scalabilityDoc, dividedSection)) {
		switch {
		case b.lang == "bash" && strings.HasPrefix(b.body, "ruralz bundle diff "):
			line = b.body
		case b.lang == "text":
			want = b.body
		}
	}
	args := strings.Fields(strings.ReplaceAll(line, "\\\n", " "))
	if len(args) == 0 || want == "" {
		t.Fatalf("%q shows the command %q and the output %q", dividedSection, line, want)
	}
	diff := func(more ...string) []byte {
		t.Helper()
		var out []byte
		if err := inDir(s.path(examplesDir), func() (err error) {
			var code int
			if out, code, err = execute(t.Context(), s.commands, append(slices.Clone(args[1:]), more...)); err == nil && code != command.ExitNegative {
				err = fmt.Errorf("exit %d, want %d for two Revisions that differ", code, command.ExitNegative)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := string(diff()); got != want {
		t.Errorf("the command prints\n%s\nand the document shows\n%s(%s)", got, want, firstDiff(got, want))
	}

	var d struct {
		From, To  struct{ Environment string }
		Resources []struct {
			Kind, Name, Change string
			Ops                []struct {
				Op       string
				Path     []any
				From, To int64
			}
		}
		Effective []any
	}
	if err := json.Unmarshal(diff("--output", "json"), &d); err != nil {
		t.Fatal(err)
	}
	if d.From.Environment != envEU || d.To.Environment != envUS || len(d.Resources) != 1 || len(d.Resources[0].Ops) != 1 || len(d.Effective) > 0 {
		t.Fatalf("the Environments differ in %+v", d)
	}
	r, op := d.Resources[0], d.Resources[0].Ops[0]
	if r.Kind != "Consumer" || r.Name != "partner-acme" || r.Change != "modified" ||
		op.Op != "replace" || fmt.Sprint(op.Path) != "[spec quotas map[name:daily-requests] limit]" || op.From != 600_000 || op.To != 400_000 {
		t.Errorf("the Environments differ in %+v, want the limit of daily-requests alone", r)
	}
}

// TestDividedQuotaShares renders what a share may be (docs/architecture/
// 02-configuration-model.md "Environment substitution"): every whole number
// from zero to the largest integer of a Bundle, in any spelling of an integer
// that YAML has, and with quotes around the expression. One that says the same
// number gives the same Revision.
func TestDividedQuotaShares(t *testing.T) {
	s := mustSuite(t)
	documented := exampleRenders(t, s, dividedQuotaBundle)[envEU].Validated.Revision.Digest.String()
	share := func(value string) [3]string {
		return [3]string{dividedEnvironments(), `PARTNER_ACME_DAILY_REQUESTS: "600000"`, `PARTNER_ACME_DAILY_REQUESTS: "` + value + `"`}
	}
	limit := "limit: ${PARTNER_ACME_DAILY_REQUESTS}"
	for _, tc := range []struct {
		name   string
		change [3]string
		want   string
	}{
		{"zero", share("0"), "0"},
		{"zero with a sign", share("-0"), "0"},
		{"one", share("1"), "1"},
		{"the largest", share("9007199254740991"), "9007199254740991"},
		{"with a sign", share("+600000"), "600000"},
		{"with leading zeros", share("0600000"), "600000"},
		{"octal", share("0o2223700"), "600000"},
		{"hexadecimal", share("0x927c0"), "600000"},
		{"expression in quotes", [3]string{dividedQuotaBundle + "/consumers/partner-acme.yaml", limit, `limit: "${PARTNER_ACME_DAILY_REQUESTS}"`}, "600000"},
		{"default", [3]string{dividedQuotaBundle + "/consumers/partner-acme.yaml", limit, "limit: ${PARTNER_ACME_DAILY_REQUESTS:-1}"}, "600000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := dividedRun(examplesWith(t, s, tc.change), envEU)
			if o := s.agreeAll(t, r); len(o.text) > 0 || o.digest == "" {
				t.Fatalf("ruralz reports\n%s", o.text)
			} else if same := o.digest == documented; same != (tc.want == "600000") {
				t.Errorf("the Revision of the document: %t, want %t", same, !same)
			}
			if got := nodeAt(t, result(t, s.cli, r), v1alpha1.KindConsumer, "partner-acme", quotaLimit("daily-requests")...); got != tc.want {
				t.Errorf("the share is %s, want %s", got, tc.want)
			}
		})
	}
}

// homeOverlay returns the overlay file with which the document pins a tenant
// to the Region of prod-eu.
func homeOverlay(t *testing.T, s *suite) string {
	t.Helper()
	for _, b := range fencedBlocks(docSection(t, s, scalabilityDoc, "### Regional versus global quotas")) {
		if b.lang == "yaml" && strings.Contains(b.caption, "`overlays/prod-eu/tenant-globex.yaml`") {
			return b.body
		}
	}
	t.Fatal("the document shows no overlay of a home Region")
	return ""
}

// TestHomeRegionOverlay renders the overlay that pins a tenant in the
// document, in a Bundle whose Environments have an overlay each: the home
// Region has the tenant's Consumer and the Route for its hostname, and the
// Revision of the other Region has neither, so nothing there can count for the
// tenant. A Node serves both.
func TestHomeRegionOverlay(t *testing.T) {
	s := mustSuite(t)
	dir := examplesWith(t, s,
		[3]string{dividedEnvironments(), "  name: prod-eu\nspec:\n  overlay: prod\n", "  name: prod-eu\nspec:\n  overlay: prod-eu\n"},
		// Without one it selects overlays/prod-us/, which may be missing.
		[3]string{dividedEnvironments(), "  name: prod-us\nspec:\n  overlay: prod\n", "  name: prod-us\nspec:\n"},
	)
	writeFiles(t, filepath.Join(dir, filepath.FromSlash(dividedQuotaBundle)), map[string]string{"overlays/prod-eu/tenant-globex.yaml": homeOverlay(t, s)})
	tenant := []hub.ID{{Kind: v1alpha1.KindConsumer, Name: "tenant-globex"}, {Kind: v1alpha1.KindRoute, Name: "tenant-globex"}}
	for env, home := range map[string]bool{envEU: true, envUS: false} {
		r := dividedRun(dir, env)
		if o := s.agreeAll(t, r); len(o.text) > 0 || o.digest == "" {
			t.Fatalf("%s: ruralz reports\n%s", env, o.text)
		}
		res := result(t, s.cli, r)
		for _, id := range tenant {
			if _, ok := res.Validated.Bundle.Get(id); ok != home {
				t.Errorf("%s has %s: %t, want %t", env, id, ok, home)
			}
		}
		for _, route := range res.Validated.Bundle.Resources() {
			if route.Kind != v1alpha1.KindRoute {
				continue
			}
			hosts, ok := route.Tree.At(diag.Path{diag.Field("spec"), diag.Field("match"), diag.Field("hosts")})
			if !ok || len(hosts.Items) == 0 {
				t.Errorf("%s: Route %s takes every hostname, that of the tenant too", env, route.Name)
			}
			for _, h := range hosts.Items {
				if h.Text == "globex.shop.example" && !home {
					t.Errorf("%s: Route %s takes the hostname of a tenant of another Region", env, route.Name)
				}
			}
		}
		if ds, err := compile.Serve(s.node, res.Validated, res.Files); err != nil || len(ds) > 0 {
			t.Errorf("%s: a Node refuses the Revision: %v\n%s", env, err, texts(ds))
		}
	}
}

// quietCompiler is the Compiler of a deployment without Nodes: none refuses a
// Revision, and nobody reverts one.
type quietCompiler struct{}

func (quietCompiler) Codes(context.Context, controlstore.Digest, []byte) ([]string, error) {
	return nil, nil
}

func (quietCompiler) Compare(context.Context, rollout.Content, rollout.Content) (rollout.Impact, error) {
	return rollout.Impact{}, nil
}

// leader returns a term of the Rollout engine over store, with an online key
// that an anchor set of an offline root lists.
func leader(t *testing.T, store *controlstoretest.Store, clk *clocktest.Fake) *rollout.Term {
	t.Helper()
	kek, err := keys.NewKEK([]byte(strings.Repeat("k", keys.KEKSize)))
	if err != nil {
		t.Fatal(err)
	}
	custody, err := keys.New(keys.Options{Store: store, KEK: kek, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	root, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := custody.PinRoot(t.Context(), &root.PublicKey, nil); err != nil {
		t.Fatal(err)
	}
	online, err := custody.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	version := signed.Time{Time: clk.Now().UTC()}
	anchors, err := signed.Sign(t.Context(), signed.KeySigner{Key: root}, signed.AnchorSet{
		Version: version, StoreEpoch: version, OnlineKeys: []signed.OnlineKey{online}, ServerCAFingerprint: "sha256:" + strings.Repeat("ab", 32),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := custody.AcceptAnchorSet(t.Context(), anchors, nil); err != nil {
		t.Fatal(err)
	}
	engine, err := rollout.New(rollout.Options{Store: store, Keys: custody, Compiler: quietCompiler{}, Replica: "conformance", Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	term := engine.Begin()
	t.Cleanup(term.End)
	return term
}

// TestDividedQuotaPromotes has Ruralz Control follow a Git repository that
// holds the Bundle of the divided Quota beside its control/, and rolls out
// what it builds. Every commit builds for both Regions, and each promotes on
// its own: a share that changes rolls out in the Cluster of its Region alone,
// and while that of one Region cannot be a limit, the other one still gets its
// new share.
func TestDividedQuotaPromotes(t *testing.T) {
	s := mustSuite(t)
	clk := clocktest.New(cliEpoch())
	store, b := s.control.open(controlCase{}, clk)
	term := leader(t, store, clk)
	server := gitserver.Start(t, gitserver.Options{})
	repo := server.Create("shop")
	cfg := &controlconfig.Config{Git: controlconfig.Git{Repository: controlconfig.Repository{URL: server.URL("shop"), Branch: "main", CAFile: server.CAFile(t)}}}
	source, err := gitops.New(gitops.Options{
		Dir: t.TempDir(), Store: store, Builder: b, Clock: clk, Actor: audit.Actor{Kind: audit.ActorReplica, Name: "conformance"},
		Definitions: definition.New(definition.Options{Store: store, Clock: clk, Active: func(k fleet.SourceKind) bool { return k == fleet.SourceGit }}),
		Config:      func() *controlconfig.Config { return cfg },
		SigningKeys: func() ([]access.SigningKey, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), controlLimit)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		source.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	files := map[string][]byte{}
	for name, data := range readTree(t, s.path(examplesDir+"/"+dividedQuotaBundle)) {
		files["bundle/"+name] = data
	}
	for name, data := range readTree(t, s.path(examplesDir+"/"+exampleControl(dividedQuotaBundle))) {
		files[controlDir+"/"+name] = data
	}
	clusters := map[string]string{envEU: "prod-eu-west", envUS: "prod-us-east"}
	// commit changes the environments file, waits until the newest build of
	// each Environment is that of the commit, lets the leader work for a few
	// minutes, and returns the builds and the Revisions that were rolled out in
	// each Cluster, oldest first.
	commit := func(message string, changes ...string) (builds map[string]fleet.Build, rolled map[string][]string) {
		t.Helper()
		text := string(files[controlDefinitions])
		for i := 0; i < len(changes); i += 2 {
			if !strings.Contains(text, changes[i]) {
				t.Fatalf("%s holds no %s", controlDefinitions, changes[i])
			}
			text = strings.Replace(text, changes[i], changes[i+1], 1)
		}
		files[controlDefinitions] = []byte(text)
		ref := repo.Commit(t, "main", gitserver.Commit{Files: maps.Clone(files), Message: message})
		if err := awaitRecords(ctx, store, clk, func(v controlstore.View) (bool, error) {
			builds = map[string]fleet.Build{}
			for env := range clusters {
				all, err := fleet.Builds(v, env)
				if err != nil || len(all) == 0 || all[0].Source.Ref != ref {
					return false, err
				}
				builds[env] = all[0]
			}
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		for range 60 {
			term.Pass(ctx)
			clk.Advance(5 * time.Second)
		}
		rolled = map[string][]string{}
		var failed error
		if err := store.View(func(v controlstore.View) {
			for env, cluster := range clusters {
				var all []fleet.Rollout
				if all, failed = fleet.Rollouts(v, cluster); failed != nil {
					return
				}
				for _, r := range all {
					if r.State != fleet.RolloutComplete {
						t.Errorf("%s: the Rollout of %s in %s is %s: %s", message, r.Digest, cluster, r.State, r.Reason)
					}
					rolled[env] = append([]string{r.Digest.String()}, rolled[env]...)
				}
			}
		}); err != nil || failed != nil {
			t.Fatal(err, failed)
		}
		return builds, rolled
	}
	want := func(what string, rolled map[string][]string, eu, us []string) {
		t.Helper()
		if !slices.Equal(rolled[envEU], eu) || !slices.Equal(rolled[envUS], us) {
			t.Fatalf("%s: the Regions rolled out\n%s\nand\n%s\nwant\n%s\nand\n%s", what,
				strings.Join(rolled[envEU], "\n"), strings.Join(rolled[envUS], "\n"), strings.Join(eu, "\n"), strings.Join(us, "\n"))
		}
	}

	documented := exampleRenders(t, s, dividedQuotaBundle)
	eu := []string{documented[envEU].Validated.Revision.Digest.String()}
	us := []string{documented[envUS].Validated.Revision.Digest.String()}
	_, rolled := commit("Add the Bundle")
	want("the shares of the document", rolled, eu, us)

	builds, rolled := commit("Lower the share of prod-us", `"400000"`, `"350000"`)
	if got := builds[envEU].Digest.String(); got != eu[0] {
		t.Errorf("the commit that lowers the share of %s builds %s for %s, want its Revision %s", envUS, got, envEU, eu[0])
	}
	us = append(us, builds[envUS].Digest.String())
	want("a share that changes", rolled, eu, us)
	if us[0] == us[1] {
		t.Error("another share has the same Revision")
	}

	builds, rolled = commit("Raise the share of prod-eu, and break that of prod-us", `"600000"`, `"650000"`, `"350000"`, `"plenty"`)
	if b := builds[envUS]; b.Succeeded() || b.Code != "RZ-CFG-005" {
		t.Errorf("%s builds from a share that is no number: %s, code %q", envUS, b.Digest, b.Code)
	}
	eu = append(eu, builds[envEU].Digest.String())
	want("a share that cannot be", rolled, eu, us)
}

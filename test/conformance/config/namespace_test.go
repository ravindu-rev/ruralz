// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	controlconfig "github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/crd"
	"github.com/ravindu-rev/ruralz/internal/control/definition"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/testkit/corpus"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The paths of ruralz-control that build the objects of a Kubernetes
// namespace (docs/architecture/04-control-plane-and-gitops.md "CRD
// sources"): the resources of a Bundle and the Environments of its run,
// applied to a fake API server as a client applies them, which the CRD
// source follows with the client of the shipped binary. One path applies
// them in the version that is stored, and one in the earlier version that the
// CustomResourceDefinitions serve beside it (webhook). The server checks no
// schema, so what the definitions refuse reaches Ruralz Control as well.
//
// An object has no file, so the path compares what each diagnostic says and
// the resource and field it is about, not where it is (unplaced), and a
// Bundle that rests on its files has no form there (unreachable).

// conformanceNamespace holds the objects of a run.
const conformanceNamespace = "conformance"

// unreachable is why the objects of a namespace cannot hold a Bundle.
type unreachable string

func (u unreachable) Error() string { return "a namespace cannot hold the Bundle: " + string(u) }

// What the objects of a namespace cannot hold.
const (
	noOverlay unreachable = "its Environments share the objects, so none has an overlay"
	noText    unreachable = "an object holds values, not the text of a file"
	noFile    unreachable = "an object is in no file"
	noPinned  unreachable = "no file stands beside an object for it to pin"
	noKind    unreachable = "the API server serves no such kind or apiVersion"
	noName    unreachable = "an object has a name, which no other of its kind has"
)

// hasOverlay reports whether Environment name of a run's environments file
// selects an overlay the Bundle holds.
func hasOverlay(ctx context.Context, s *suite, r run, name string) (bool, error) {
	if r.environments == "" {
		return false, nil
	}
	envs, err := s.cli.ReadEnvironments(ctx, environmentsSource(r.environments))
	if err != nil {
		return false, err
	}
	b, err := s.cli.Parse(ctx, loaderSource(r.bundle))
	if err != nil {
		return false, err
	}
	env, _ := envs.Select(name)
	return env != nil && slices.Contains(b.Overlays(), env.Overlay), nil
}

// inNamespace returns why the namespace of the run's Environment cannot hold
// its Bundle, nil when it can.
func (s *suite) inNamespace(ctx context.Context, in controlCase, r run) error {
	if overlay, err := hasOverlay(ctx, s, r, r.env); err != nil {
		return err
	} else if overlay {
		return noOverlay
	}
	_, err := objectsOf(ctx, s, in, r, storedVersion)
	return err
}

// objectsOf returns the objects that hold the base files of a run's Bundle,
// each as the JSON its author applies in apiVersion, or why no object can.
func objectsOf(ctx context.Context, s *suite, in controlCase, r run, apiVersion string) ([]string, error) {
	b, err := s.cli.Parse(ctx, loaderSource(r.bundle))
	if err != nil {
		return nil, err
	}
	for _, d := range b.Diagnostics() {
		switch {
		case d.Resource != nil:
		case d.Code == "RZ-CFG-016":
			return nil, noFile
		case d.Path.String() == "metadata.name":
			return nil, noName
		default:
			return nil, noText
		}
	}
	var out []string
	seen := map[hub.ID]bool{}
	for _, f := range b.Files() {
		if f.Overlay != "" {
			continue
		}
		name := f.Path
		if _, ok := in.bundle[name]; !ok {
			// A one-file Bundle is the ruralz.yaml of its case.
			name = bundleRoot
		}
		docs, err := documentsOf(ctx, name, in.bundle[name])
		if err != nil {
			return nil, err
		}
		for _, d := range docs {
			res := resourceOf(d)
			switch {
			case !s.cli.Converters().Serves(res.APIVersion) || !slices.ContainsFunc(kubeapi.RuralzKinds(), func(k kubeapi.Kind) bool { return !k.Cluster && k.Kind == string(res.ID.Kind) }):
				return nil, noKind
			case res.ID.Kind == v1alpha1.KindGateway && name != bundleRoot:
				return nil, noFile
			case res.ID.Name == "" || seen[res.ID]:
				return nil, noName
			case pinsFile(d, res):
				return nil, noPinned
			}
			seen[res.ID] = true
			text, err := objectOf(d, apiVersion)
			if err != nil {
				return nil, err
			}
			out = append(out, text)
		}
	}
	return out, nil
}

// pinsFile reports whether d, the document of res, pins a file of its Bundle
// by digest (docs/architecture/02-configuration-model.md "Content pinned by
// digest"). One whose path no Bundle can hold is refused as it is, wherever
// it is written.
func pinsFile(d profile.Document, res *tree.Resource) bool {
	return slices.ContainsFunc(hub.PinnedFields(), func(f hub.PinnedField) bool {
		kind, at := f.Site()
		if res.ID.Kind != kind {
			return false
		}
		pin, _ := d.Root.At(at)
		file, ok := pin.Get("file")
		return ok && pinned.PathReason(file.Text) == ""
	})
}

// documentsOf parses a file that has no finding.
func documentsOf(ctx context.Context, name string, data []byte) ([]profile.Document, error) {
	format, _ := profile.FormatOf(name)
	docs, ds, err := profile.Parse(ctx, data, 0, name, format, profile.Options{})
	if err == nil && len(ds) > 0 {
		err = noText
	}
	return docs, err
}

// objectOf returns a document as the object of a client that applies it in
// apiVersion, such as ruralz.io/v1alpha1, the one thing that differs
// (docs/architecture/02-configuration-model.md "Kubernetes mapping").
func objectOf(d profile.Document, apiVersion string) (string, error) {
	var text bytes.Buffer
	if err := profile.EncodeJSON(&text, d.Root, profile.EncodeOptions{Verbatim: true}); err != nil {
		return "", err
	}
	dec := json.NewDecoder(&text)
	dec.UseNumber()
	var o map[string]any
	if err := dec.Decode(&o); err != nil {
		return "", err
	}
	o["apiVersion"] = apiVersion
	out, err := json.Marshal(o)
	return string(out), err
}

// fromNamespace builds a case as the CRD source does, from the objects of a
// namespace bound to every Environment of the run that has no overlay. They
// are applied in apiVersion. In the stored one no object goes through the
// webhook, from the client to the conditions that the source writes. In the
// earlier one the API server converts every object.
func (c *control) fromNamespace(t testing.TB, apiVersion string) func(context.Context, controlCase, run) (map[string]outcome, error) {
	var hook *webhook
	return func(ctx context.Context, in controlCase, r run) (map[string]outcome, error) {
		objects, err := objectsOf(ctx, c.s, in, r, apiVersion)
		if err != nil {
			return nil, err
		}
		settings := controlconfig.CRD{ControlKinds: true}
		all := in.environments
		in.environments = nil
		for _, name := range all {
			if overlay, err := hasOverlay(ctx, c.s, r, name); err != nil {
				return nil, err
			} else if !overlay {
				in.environments = append(in.environments, name)
				settings.Bindings = append(settings.Bindings, controlconfig.CRDBinding{Namespace: conformanceNamespace, Environment: name})
			}
		}
		clk := clocktest.New(cliEpoch())
		if hook == nil {
			if hook, err = newWebhook(t); err != nil { //nolint:contextcheck // the webhook serves the later cases too.
				return nil, err
			}
		}
		api, err := hook.cluster(clk) //nolint:contextcheck // the API server runs until Close.
		if err != nil {
			return nil, err
		}
		defer api.Close()
		environments, err := documentsOf(ctx, environmentsName, in.definitions)
		if err != nil {
			return nil, err
		}
		for _, d := range environments {
			text, err := objectOf(d, apiVersion)
			if err != nil {
				return nil, err
			}
			objects = append(objects, text)
		}
		if err := api.Apply("kubectl", conformanceNamespace, objects...); err != nil { //nolint:contextcheck // the API server calls the webhook on a context of its own.
			return nil, err
		}
		account := t.TempDir()
		if err := api.Account("ruralz-control", kubeapi.All()).WriteFiles(account); err != nil {
			return nil, err
		}
		env := api.Env()
		store, b := c.open(in, clk)
		if apiVersion != storedVersion {
			store, b = c.openPreview(clk)
		}
		source := crd.New(crd.Options{
			Store: store, Clock: clk, Settings: func() controlconfig.CRD { return settings },
			Connect: func() (crd.API, error) {
				client, err := kube.NewInCluster(kube.Options{
					LookupEnv:         func(name string) (string, bool) { v, ok := env[name]; return v, ok },
					ServiceAccountDir: account, UserAgent: binaryControl, QPS: -1,
				})
				if err != nil {
					return nil, err
				}
				return client.Objects(crd.Group, path.Base(earlierVersion), path.Base(storedVersion))
			},
			Builder: crd.NewRevisions(store, b), Definer: definition.New(definition.Options{Store: store, Clock: clk}), Views: c.views,
		})
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			source.Lead(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
		var out map[string]outcome
		if err := awaitRecords(ctx, store, clk, func(v controlstore.View) (ok bool, err error) {
			out, ok, err = recorded(v, fleet.SourceCRD, "", in)
			return ok, err
		}); err != nil {
			return nil, err
		}
		if apiVersion != storedVersion {
			if err := converted(api); err != nil {
				return nil, err
			}
		} else if calls := api.Conversions(); len(calls) > 0 {
			return nil, fmt.Errorf("%s goes through the conversion webhook, from %s to %s, though it was applied in the stored version", calls[0].Object, calls[0].From, calls[0].To)
		}
		for name, o := range out {
			objects, err := outcomeOf(unplaced(o.list), o.digest)
			if err != nil {
				return nil, err
			}
			objects.recorded, objects.unplaced, objects.undefined = true, true, o.undefined
			out[name] = objects
		}
		return out, nil
	}
}

// unplaced returns ds without a position, in the order of what they say.
func unplaced(ds diag.List) diag.List {
	out := slices.Clone(ds)
	for i := range out {
		out[i].Location = diag.Location{}
		out[i].Related = slices.Clone(out[i].Related)
		for j := range out[i].Related {
			out[i].Related[j].Location = diag.Location{}
		}
	}
	slices.SortStableFunc(out, func(a, b diag.Diagnostic) int { return bytes.Compare(a.AppendText(nil), b.AppendText(nil)) })
	return out
}

// unchosen returns ds without the warning that an apiVersion is deprecated.
// An object has the version it is read in, which its author did not choose, so
// Ruralz Control does not warn of it; the API server warns of the one they
// wrote (docs/architecture/02-configuration-model.md "Kubernetes mapping").
func unchosen(ds diag.List) diag.List {
	return slices.DeleteFunc(slices.Clone(ds), func(d diag.Diagnostic) bool {
		return d.Code == convert.CodeDeprecated && d.Path.String() == "apiVersion"
	})
}

// outOfNamespace returns the negative fixtures whose Bundle the objects of a
// namespace cannot hold, each with why.
func outOfNamespace() map[string]unreachable {
	return map[string]unreachable{
		"RZ-CFG-001-byte-order-mark":              noText,
		"RZ-CFG-001-depth":                        noText,
		"RZ-CFG-001-lfs-pointer":                  noText,
		"RZ-CFG-001-not-utf8":                     noText,
		"RZ-CFG-001-syntax":                       noText,
		"RZ-CFG-002-duplicate-key":                noText,
		"RZ-CFG-003-alias-expansion":              noText,
		"RZ-CFG-003-anchor":                       noText,
		"RZ-CFG-003-merge-key":                    noText,
		"RZ-CFG-004-custom-tag":                   noText,
		"RZ-CFG-004-tag-directive":                noText,
		"RZ-CFG-005-graphql-operation-supergraph": noPinned,
		"RZ-CFG-005-graphql-target-types":         noPinned,
		"RZ-CFG-005-hedge-no-idempotency":         noPinned,
		"RZ-CFG-005-missing-name":                 noName,
		"RZ-CFG-005-overlay-patch":                noOverlay,
		"RZ-CFG-005-root-not-mapping":             noText,
		"RZ-CFG-005-trusted-document-depth":       noPinned,
		"RZ-CFG-005-trusted-document-hash":        noPinned,
		"RZ-CFG-005-trusted-document-supergraph":  noPinned,
		"RZ-CFG-006-overlay-dispatch":             noOverlay,
		"RZ-CFG-007-unknown-kind":                 noKind,
		"RZ-CFG-007-unserved-api-version":         noKind,
		"RZ-CFG-008-duplicate-identity":           noName,
		"RZ-CFG-008-overlay-files":                noOverlay,
		"RZ-CFG-016-gateway-outside":              noFile,
		"RZ-CFG-016-no-root":                      noFile,
		"RZ-CFG-016-overlay-gateway":              noOverlay,
		"RZ-CFG-017-environment-in-bundle":        noKind,
		"RZ-CFG-025-deprecated-api-version":       noKind,
		"RZ-CFG-025-deprecated-field":             noKind,
		"RZ-CFG-027-pinned-file":                  noPinned,
		"RZ-CFG-030-overlay-api-version":          noOverlay,
		"RZ-CFG-061-broken-rule":                  noPinned,
		"RZ-CFG-061-call-without-rule":            noPinned,
		"RZ-CFG-061-equal-rules":                  noPinned,
		"RZ-CFG-061-missing-import":               noPinned,
		"RZ-CFG-061-no-rule":                      noPinned,
		"RZ-CFG-061-rule-of-a-stream":             noPinned,
		"RZ-CFG-061-rule-out-of-reach":            noPinned,
		"RZ-CFG-062-supergraph-access":            noPinned,
		"RZ-CFG-062-supergraph-syntax":            noPinned,
		"RZ-CFG-062-unmapped-subgraph":            noPinned,
		"RZ-CFG-063-descriptors-directory":        noPinned,
		"RZ-CFG-063-overlay-documents":            noOverlay,
		"RZ-CFG-063-supergraph-missing":           noPinned,
		"RZ-CFG-064-described-stream":             noPinned,
	}
}

// pinningBundles returns the golden entries, by their base (corpus.EntryBase),
// and the examples whose Bundle pins files, which the objects of a namespace
// cannot hold for any Environment.
func pinningBundles() []string { return []string{pinnedEntry, transcodingBundle, graphQLBundle} }

// TestNamespaceReach holds which Bundles the path of a Kubernetes namespace
// leaves out (agree), so that none is left out unseen: the negative fixtures
// of outOfNamespace, and of the entries that render and the examples each
// run for an Environment whose overlay the Bundle holds and each run of
// pinningBundles, no other.
func TestNamespaceReach(t *testing.T) {
	s := mustSuite(t)
	// left returns why the namespace cannot hold the runs of r, by their
	// Environments, and how many it holds.
	left := func(t *testing.T, r run) (map[string]unreachable, int) {
		t.Helper()
		out := map[string]unreachable{}
		all := s.runsOf(t, &controlPath{}, r)
		for _, one := range all {
			in, err := s.caseOf(t.Context(), t, one)
			if err != nil {
				t.Fatal(err)
			}
			err = s.inNamespace(t.Context(), in, one)
			var why unreachable
			if errors.As(err, &why) {
				out[one.env] = why
			} else if err != nil {
				t.Fatal(err)
			}
		}
		return out, len(all) - len(out)
	}
	want := outOfNamespace()
	for _, e := range s.negatives() {
		name := strings.TrimPrefix(e.Name, corpus.NegativeDir+"/")
		t.Run(name, func(t *testing.T) {
			why, listed := want[name]
			delete(want, name)
			got, held := left(t, fixtureRun(s, e))
			if listed == (held > 0) {
				t.Errorf("a namespace holds %d of its runs, and the list names it: %t", held, listed)
			}
			for env, g := range got {
				if g != why {
					t.Errorf("Environment %q: %v, want %v", env, g, why)
				}
			}
		})
	}
	for name := range want {
		t.Errorf("the list names %s, which the corpus does not hold", name)
	}

	renders := func(t *testing.T, name, bundle, envFile string) {
		t.Helper()
		pins, overlays := slices.Contains(pinningBundles(), name), map[string]string{}
		if envFile != "" {
			overlays = s.overlays(t, envFile)
		}
		for _, r := range s.renders(t, envFile) {
			var want unreachable
			if _, err := os.Stat(filepath.Join(bundle, "overlays", overlays[r])); err == nil && overlays[r] != "" {
				want = noOverlay
			} else if pins {
				want = noPinned
			}
			got, _ := left(t, renderRun(bundle, envFile, r))
			if why := got[strings.TrimPrefix(r, noEnv)]; why != want {
				t.Errorf("render %s is left out for %q, want %q", r, why, want)
			}
		}
	}
	for i := range s.corpus.Entries {
		if e := &s.corpus.Entries[i]; e.Kind != corpus.Negative {
			t.Run(strings.ReplaceAll(e.Name, "/", " "), func(t *testing.T) {
				dir, envFile := entryDir(s, e)
				base, _ := corpus.EntryBase(goldenName(e))
				for _, b := range e.Bundles {
					renders(t, base, filepath.Join(dir, b.Name), envFile)
				}
			})
		}
	}
	for _, x := range exampleBundles(t, s) {
		t.Run(examplesDir+" "+x, func(t *testing.T) {
			renders(t, exampleEntry(x), s.path(examplesDir+"/"+x), s.exampleEnvironments(x))
		})
	}
}

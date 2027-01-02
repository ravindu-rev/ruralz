// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/testkit/apiserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// crdsFile are the definitions that an operator applies.
const crdsFile = "../../../deploy/crds/ruralz-crds.yaml"

// custom returns the YAML of an object of ruralz.io in a version, with a spec in
// flow style.
func custom(version, kind, name, spec string) string {
	return fmt.Sprintf("apiVersion: ruralz.io/%s\nkind: %s\nmetadata: {name: %s}\nspec: %s\n", version, kind, name, spec)
}

// inVersions is where the definitions of a file have the objects of their kinds:
// the versions served, and the one stored.
type inVersions struct {
	served []string
	stored string
}

// versionsIn returns the versions of each definition of a file by its name.
func versionsIn(t *testing.T, name string) map[string]inVersions {
	t.Helper()
	out := map[string]inVersions{}
	for _, text := range documents(t, name) {
		var o struct {
			Metadata struct{ Name string }
			Spec     struct {
				Versions []struct {
					Name            string
					Served, Storage bool
				}
			}
		}
		if err := json.Unmarshal([]byte(text), &o); err != nil {
			t.Fatal(err)
		}
		var in inVersions
		for _, v := range o.Spec.Versions {
			if v.Served {
				in.served = append(in.served, v.Name)
			}
			if v.Storage {
				in.stored = v.Name
			}
		}
		out[o.Metadata.Name] = in
	}
	return out
}

// TestStorageVersionIsServedBefore holds the definitions to the rule that a
// version becomes the one objects are stored in no earlier than in the minor
// release after the one that adds it
// (docs/engineering/04-release-versioning-and-compatibility.md "Control plane
// and data plane version skew"): the release before serves what they store, so
// its replicas read every object while an upgrade runs and after the way back.
func TestStorageVersionIsServedBefore(t *testing.T) {
	before := os.Getenv(binaries.EnvReleasedDir)
	if before == "" {
		t.Skipf("%s names no definitions of the previous release, which make released leaves there", binaries.EnvReleasedDir)
	}
	old, now := versionsIn(t, filepath.Join(before, "crds.yaml")), versionsIn(t, crdsFile)
	compared := 0
	for name, in := range now {
		if !slices.Contains(in.served, in.stored) {
			t.Errorf("%s stores objects in %q and serves %v", name, in.stored, in.served)
		}
		was, defined := old[name]
		if !defined {
			continue
		}
		if compared++; !slices.Contains(was.served, in.stored) {
			t.Errorf("%s stores objects in %q, which the release before does not serve: it serves %v", name, in.stored, was.served)
		}
	}
	if compared == 0 {
		t.Errorf("the release before has the definitions %v, and none of %v", slices.Sorted(maps.Keys(old)), slices.Sorted(maps.Keys(now)))
	}
}

// TestDefinitions applies the definitions as an operator does and holds
// Kubernetes to what docs/architecture/02-configuration-model.md "Kubernetes
// mapping" says of an object in each version that the release serves: what the
// API server refuses, what it stores, and how the writes of two managers come
// together.
func TestDefinitions(t *testing.T) {
	eachOfficial(t, func(t *testing.T, r apiserver.Release) {
		for _, version := range servedVersions() {
			t.Run(version, func(t *testing.T) { testDefinitions(t, r, version) })
		}
	})
}

func testDefinitions(t *testing.T, r apiserver.Release, version string) {
	const ns = "shop-prod"
	// The spec of each is what the API server is asked about.
	refused := map[string]struct{ kind, name, spec, want string }{
		"an unknown field":                       {"Upstream", "orders", `{protocol: http, nope: 1}`, `unknown field "spec.nope"`},
		"a missing field":                        {"Upstream", "orders", `{}`, "spec.protocol: Required value"},
		"a value that the enum lacks":            {"Upstream", "orders", `{protocol: ftp}`, `spec.protocol: Unsupported value: "ftp"`},
		"a string that its pattern refuses":      {"Route", "orders", `{match: {path: {prefix: /}}, timeout: soon}`, "spec.timeout in body should match"},
		"a list that lacks an entry":             {"Gateway", "edge", `{listeners: []}`, "have at least 1 item"},
		"two entries of one key":                 {"Gateway", "edge", `{listeners: [{name: a, protocol: http, port: 80}, {name: a, protocol: http, port: 81}]}`, "Duplicate value"},
		"fields that exclude each other":         {"Route", "orders", `{match: {path: {prefix: /}}, upstreams: [{name: orders}], redirect: {path: /new}}`, "at most one of "},
		"a Gateway that takes nothing":           {"Gateway", "edge", `{admin: {port: 9901}}`, "at least one of listeners, eventSources is required"},
		"a Gateway that says nothing":            {"Gateway", "edge", `{}`, "at least one of listeners, eventSources is required"},
		"a field that another one asks for":      {"Gateway", "edge", `{listeners: [{name: a, protocol: http, port: 80}], stateStore: {driver: redis}}`, "url is required when driver is redis"},
		"a name that Ruralz does not take":       {"Upstream", "orders.v1", `{protocol: http}`, "metadata.name in body should match"},
		"${VAR} in a number":                     {"Gateway", "edge", `{listeners: [{name: a, protocol: http, port: "${PORT}"}]}`, "must be of type integer"},
		"${VAR} in a boolean":                    {"Cluster", "prod", `{environment: prod, region: eu, rollout: {strategy: all-at-once, autoRollback: "${ROLLBACK}"}}`, "must be of type boolean"},
		"${VAR} in a string with an enum":        {"Upstream", "orders", `{protocol: "${PROTOCOL}"}`, "Unsupported value"},
		"${VAR} in a string with a pattern":      {"Route", "orders", `{match: {path: {prefix: /}}, timeout: "${TIMEOUT}"}`, "spec.timeout in body should match"},
		"a plain yes, which YAML 1.1 reads true": {"Environment", "prod", `{variables: {DEBUG: yes}}`, "must be of type string"},
	}
	kept := map[string]struct{ kind, plural, spec string }{
		"what its author left out":          {"Gateway", "gateways", `{listeners: [{name: a, protocol: http, port: 80}], limits: {}}`},
		"a Gateway that only reads topics":  {"Gateway", "gateways", `{eventSources: [{name: orders, upstream: kafka, topics: [orders.created], group: shop}]}`},
		"${VAR} in an unconstrained string": {"Upstream", "upstreams", `{protocol: http, endpoints: [{address: "${HOST}:8080"}]}`},
		"the config of a Policy":            {"Policy", "policies", `{type: headers, config: {response: {set: [{name: x-a, value: "${A}"}]}, unchecked: [1, {b: [c]}]}}`},
		"a quoted yes":                      {"Environment", "environments", `{variables: {DEBUG: "yes"}}`},
	}
	parent := shared(t, r)
	parent.namespace(ns, nil)
	file := func(args ...string) string {
		t.Helper()
		out, err := parent.kubectl("", append(args, "--filename", crdsFile)...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// The API server deletes the objects of a definition with it.
	t.Cleanup(func() { file("delete", "--wait", "--timeout="+limit.String()) })
	file("apply")
	file("wait", "--for=condition=Established", "--timeout="+limit.String())
	names := definitionNames(t)
	for _, name := range names {
		d, _ := parent.Definition(name)
		conditions, _, err := unstructured.NestedSlice(d, "status", "conditions")
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]any{}
		for _, c := range conditions {
			c := c.(map[string]any)
			got[c["type"].(string)] = c["status"]
		}
		// A schema that is not structural would have a condition of its own.
		equal(t, name+": conditions", got, map[string]any{"Established": "True", "NamesAccepted": "True"})
	}
	again := strings.Fields(strings.ReplaceAll(file("apply"), "customresourcedefinition.apiextensions.k8s.io/", ""))
	equal(t, "definitions that a second apply leaves alone", strings.Count(strings.Join(again, " "), " unchanged"), len(names))

	apply := func(o *official, object string, args ...string) error {
		_, err := o.kubectl(object, append([]string{"apply", "--namespace=" + ns, "--filename=-"}, args...)...)
		return err
	}
	stored := func(t *testing.T, o *official, plural, name string) map[string]any {
		t.Helper()
		in := ns
		if plural == "environments" {
			in = ""
		}
		object, err := o.Get(o.ctx, "ruralz.io/"+version, plural, in, name)
		if err != nil {
			t.Fatal(err)
		}
		return object
	}
	specified := func(t *testing.T, what string, object map[string]any, want string) {
		t.Helper()
		var spec map[string]any
		if err := yaml.Unmarshal([]byte(want), &spec); err != nil {
			t.Fatal(err)
		}
		equal(t, what, object["spec"], any(spec))
	}
	t.Run("tells whoever writes in a deprecated version which one to use", func(t *testing.T) {
		notice, deprecated := convert.Deprecated("ruralz/" + version)
		for _, k := range kubeapi.RuralzKinds() {
			want := ""
			if deprecated {
				want = fmt.Sprintf("ruralz.io/%s %s is deprecated and is removed in %s; use %s", version, k.Kind, notice.Removal, strings.Replace(notice.Replacement, "ruralz/", "ruralz.io/", 1))
			}
			equal(t, k.Kind, shared(t, r).deprecation("ruralz.io/"+version, k.Kind), want)
		}
	})
	for _, name := range slices.Sorted(maps.Keys(refused)) {
		t.Run("refuses "+name, func(t *testing.T) {
			c := refused[name]
			if err := apply(shared(t, r), custom(version, c.kind, c.name, c.spec)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("an apply of the %s %s says %v, want %q", c.kind, c.spec, err, c.want)
			}
		})
	}
	for _, name := range slices.Sorted(maps.Keys(kept)) {
		t.Run("keeps "+name, func(t *testing.T) {
			o, c := shared(t, r), kept[name]
			if err := apply(o, custom(version, c.kind, "kept", c.spec)); err != nil {
				t.Fatal(err)
			}
			specified(t, "the spec", stored(t, o, c.plural, "kept"), c.spec)
		})
	}
	t.Run("drops an unknown field that no one asks about", func(t *testing.T) {
		o := shared(t, r)
		if err := apply(o, custom(version, "Upstream", "dropped", `{protocol: http, nope: 1}`), "--validate=ignore"); err != nil {
			t.Fatal(err)
		}
		specified(t, "the spec", stored(t, o, "upstreams", "dropped"), `{protocol: http}`)
	})
	t.Run("takes no status with an object", func(t *testing.T) {
		o := shared(t, r)
		const status = "status: {conditions: [{type: Accepted, status: 'True', reason: Accepted, message: mine, lastTransitionTime: '2026-01-01T00:00:00Z'}]}\n"
		if err := apply(o, custom(version, "Upstream", "stated", `{protocol: http}`)+status); err != nil {
			t.Fatal(err)
		}
		if got := stored(t, o, "upstreams", "stated")["status"]; got != nil {
			t.Errorf("the object has the status %v of its author", got)
		}
	})
	t.Run("merges the lists of two managers by key", func(t *testing.T) {
		o := shared(t, r)
		for _, manager := range []struct{ name, spec string }{
			{"team-a", `{listeners: [{name: public, protocol: http, port: 8080}]}`},
			{"team-b", `{listeners: [{name: internal, protocol: http, port: 8081}]}`},
			{"team-a", `{listeners: [{name: public, protocol: http, port: 80}]}`},
		} {
			if err := apply(o, custom(version, "Gateway", "shared", manager.spec), "--server-side", "--field-manager="+manager.name); err != nil {
				t.Fatal(err)
			}
		}
		specified(t, "the spec", stored(t, o, "gateways", "shared"), `{listeners: [{name: public, port: 80, protocol: http}, {name: internal, port: 8081, protocol: http}]}`)
	})
	t.Run("in a server-side apply", func(t *testing.T) { testServerSideApply(t, r, ns, version) })
	t.Run("lists the objects of every kind with their columns", func(t *testing.T) {
		o := shared(t, r)
		if err := apply(o, custom(version, "Upstream", "listed", `{protocol: grpc}`)); err != nil {
			t.Fatal(err)
		}
		out, err := o.kubectl("", "get", "ruralz", "--namespace="+ns)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for line := range strings.Lines(out) {
			fields := strings.Fields(line)
			if len(fields) > 1 && fields[1] == "PROTOCOL" || len(fields) > 0 && fields[0] == "upstream.ruralz.io/listed" {
				got = append(got, strings.Join(fields[:len(fields)-1], " "))
			}
		}
		// The two conditions are empty until Ruralz Control wrote them.
		equal(t, "the table of the Upstreams", got, []string{"NAME PROTOCOL ACCEPTED PROGRAMMED", "upstream.ruralz.io/listed grpc"})
	})
}

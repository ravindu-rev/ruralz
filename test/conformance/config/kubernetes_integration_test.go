// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package config

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/testkit/apiserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// kubernetesStart bounds the start of an API server, far above what one takes.
const kubernetesStart = 2 * time.Minute

// refusal matches how kubectl begins to say that the API server refuses one of
// the objects of a list.
var refusal = regexp.MustCompile(`(?m)(^|: )(Error from server|The \w+ "[^"]+" is invalid)`)

// TestGoldenObjectsOnKubernetes is TestGoldenObjects on the API server of
// Kubernetes itself, whose definitions are those of deploy/crds/ruralz-crds.yaml
// in two versions, so that every resource meets their schemas and rules as well
// (docs/engineering/03-testing-and-quality-strategy.md "Golden tests"). They
// refuse a resource that has a ${VAR} where the field is no unconstrained string
// (docs/architecture/02-configuration-model.md "Kubernetes mapping"), and none
// other of the corpus.
func TestGoldenObjectsOnKubernetes(t *testing.T) {
	releases := apiserver.Selected(t)
	if len(releases) == 0 {
		t.Skipf("%s=apiserver selects the official API servers of Kubernetes, which make kubernetes installs into bin/", apiserver.EnvKubernetes)
	}
	s := mustSuite(t)
	groups := goldenResources(t, s)
	for _, r := range releases {
		t.Run("v"+r.Version, func(t *testing.T) {
			t.Parallel()
			k := newKubernetes(t, s, r)
			for _, written := range []string{storedVersion, laterVersion} {
				k.check(groups, written)
			}
			succeeded, failed, err := k.Conversions(t.Context())
			if err != nil || len(failed) > 0 || succeeded == 0 {
				t.Errorf("%d calls of the conversion webhook succeeded, and these did not: %v, %v", succeeded, failed, err)
			}
		})
	}
}

// kubernetes is an official API server that serves the definitions in two
// versions and converts through the webhook.
type kubernetes struct {
	*apiserver.Server
	t *testing.T
}

// newKubernetes starts one, which ends with t.
func newKubernetes(t *testing.T, s *suite, r apiserver.Release) *kubernetes {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), kubernetesStart)
	defer cancel()
	server, err := r.Start(ctx, apiserver.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(server.Log())
		}
		server.Close()
	})
	k := &kubernetes{Server: server, t: t}
	address, authority, err := serveConversion(t, pki.LeafOptions{IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}})
	if err != nil {
		t.Fatal(err)
	}
	stanza := conversionBy(map[string]any{"url": "https://" + address + conversion.Path, "caBundle": authority})
	// kubectl reads the file as that of an operator.
	text := k.kubectl("", "create", "--dry-run=client", "--output=json", "--filename="+s.path("deploy/crds/ruralz-crds.yaml"))
	var definitions []string
	for dec := json.NewDecoder(strings.NewReader(text)); ; {
		var one json.RawMessage
		if err := dec.Decode(&one); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		both, err := kubeapi.InVersions(string(one), path.Base(storedVersion), path.Base(laterVersion))
		if err != nil {
			t.Fatal(err)
		}
		definition := decoded(t, []byte(both))
		definition["spec"].(map[string]any)["conversion"] = stanza
		definitions = append(definitions, encoded(t, definition))
	}
	if len(definitions) != len(kubeapi.RuralzKinds()) {
		t.Fatalf("ruralz-crds.yaml holds %d definitions, want one for each of the %d kinds", len(definitions), len(kubeapi.RuralzKinds()))
	}
	k.kubectl(list(definitions), "create", "--filename=-")
	k.kubectl("", "wait", "--for=condition=Established", "--all", "--timeout="+kubernetesStart.String(), "customresourcedefinitions")
	return k
}

// kubectl runs a command that is to succeed.
func (k *kubernetes) kubectl(stdin string, args ...string) string {
	k.t.Helper()
	out, _, err := k.Kubectl(k.t.Context(), stdin, args...)
	if err != nil {
		k.t.Fatal(err)
	}
	return out
}

// list returns a list of objects, each JSON.
func list(objects []string) string {
	return `{"apiVersion":"v1","kind":"List","items":[` + strings.Join(objects, ",") + `]}`
}

// decoded returns a JSON object.
func decoded(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var o map[string]any
	if err := json.Unmarshal(b, &o); err != nil {
		t.Fatal(err)
	}
	return o
}

// encoded returns the JSON of an object.
func encoded(t *testing.T, o map[string]any) string {
	t.Helper()
	b, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// check applies the resources of every group in the version written and reads
// each in both. A Bundle has a namespace of its own. The name of an Environment
// or a Cluster, which is in no namespace, begins with that of its group.
func (k *kubernetes) check(groups []goldenGroup, written string) {
	k.t.Helper()
	type place struct{ kind, namespace, name string }
	docs := map[place]profile.Document{}
	object := func(at place, apiVersion string) map[string]any {
		text, err := objectOf(docs[at], apiVersion)
		if err != nil {
			k.t.Fatal(err)
		}
		o := decoded(k.t, []byte(text))
		o["metadata"].(map[string]any)["name"] = at.name
		return o
	}
	var namespaces, objects []string
	for _, g := range groups {
		own := strings.ReplaceAll(g.name, "/", "-") + "-" + path.Base(written)
		for bundle, ds := range g.docs {
			namespace, prefix := own+"-"+bundle, ""
			if bundle == "" {
				namespace, prefix = "", own+"-"
			} else {
				namespaces = append(namespaces, encoded(k.t, map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": namespace}}))
			}
			for _, d := range ds {
				id := resourceOf(d).ID
				at := place{string(id.Kind), namespace, prefix + id.Name}
				docs[at] = d
				o := object(at, written)
				if namespace != "" {
					o["metadata"].(map[string]any)["namespace"] = namespace
				}
				objects = append(objects, encoded(k.t, o))
			}
		}
	}
	k.kubectl(list(namespaces), "create", "--filename=-")
	_, _, refused := k.Kubectl(k.t.Context(), list(objects), "apply", "--server-side", "--filename=-")

	missing := 0
	for _, read := range []string{storedVersion, laterVersion} {
		stored := map[place]map[string]any{}
		for _, kind := range kubeapi.RuralzKinds() {
			b, err := k.Get(k.t.Context(), "/apis/"+read+"/"+kind.Plural)
			if err != nil {
				k.t.Fatal(err)
			}
			var all struct{ Items []json.RawMessage }
			if err := json.Unmarshal(b, &all); err != nil {
				k.t.Fatal(err)
			}
			for _, item := range all.Items {
				o := decoded(k.t, item)
				meta := o["metadata"].(map[string]any)
				namespace, _ := meta["namespace"].(string)
				stored[place{kind.Kind, namespace, meta["name"].(string)}] = o
			}
		}
		for at := range docs {
			want := object(at, read)
			o, ok := stored[at]
			if !ok {
				if read == storedVersion {
					missing++
				}
				if !strings.Contains(encoded(k.t, want), "${") {
					k.t.Errorf("%v, written in %s, is refused and has no variable: %v", at, written, refused)
				}
				continue
			}
			if got := decoded(k.t, []byte(withoutServer(k.t, o))); !reflect.DeepEqual(got, want) {
				k.t.Errorf("%v, written in %s and read in %s:\n%s\nwant:\n%s", at, written, read, encoded(k.t, got), encoded(k.t, want))
			}
		}
	}
	said := 0
	if refused != nil {
		said = len(refusal.FindAllString(refused.Error(), -1))
	}
	if said != missing {
		k.t.Errorf("written in %s: the API server refuses %d resources and lacks %d: %v", written, said, missing, refused)
	}
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/control"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
)

// The names that a release of the Helm chart gives its replicas, by their
// ordinal, and the Service of its conversion webhook.
const (
	podHost        = "ruralz-control-%d.ruralz-control-peers.gateways.svc"
	webhookService = "gateways/ruralz-control-webhook"
	webhookHost    = "ruralz-control-webhook.gateways.svc"
)

// product is a release of Ruralz Control, zero for what this build is.
type product struct {
	// version is the binary's, serving what it serves of the roadmap, and
	// releases the product versions up to it that first served an apiVersion
	// or raised a schema level.
	version  string
	serving  *milestone.Serving
	releases []builder.Release
	// objects are the versions of ruralz.io that it reads objects in, nil for
	// every one that it serves.
	objects []string
}

// kubernetes is a Kubernetes cluster that a deployment of Ruralz Control runs
// in as a release of the Helm chart: the API server, on the site's clock, and
// the network, where the names of Pods and Services lead to the replicas.
type kubernetes struct {
	*kubeapi.Server
	d *deployment
	// account holds the files of the replicas' service account.
	account string
	// turn picks the replica that the webhook's Service leads to next.
	turn atomic.Uint64
}

// inKubernetes has the deployment that is set up next be a release of the Helm
// chart.
func (s *site) inKubernetes(t *testing.T) *kubernetes {
	t.Helper()
	k := &kubernetes{account: s.owner.TempDir()}
	server, err := kubeapi.New(kubeapi.Options{Now: s.clk.Now, Services: func(ctx context.Context, namespace, name string, port int) (net.Conn, error) {
		address, err := k.resolve(net.JoinHostPort(name+"."+namespace+".svc", strconv.Itoa(port))) //nolint:contextcheck // the harness asks the pods on the test's context.
		if err != nil {
			return nil, err
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", address)
	}})
	if err != nil {
		t.Fatal(err)
	}
	k.Server, s.kubernetes = server, k
	return k
}

// grant gives the service account of the replicas what the Helm chart does: it
// reads the objects and writes their status, and with a chart that has the
// conversion webhook it reads and changes their definitions.
func (k *kubernetes) grant(t *testing.T, webhook bool) {
	t.Helper()
	var rules []kubeapi.Rule
	for _, kind := range kubeapi.RuralzKinds() {
		rules = append(rules, kubeapi.Rule{Resource: kind.Plural, Verbs: []string{"list", "watch"}}, kubeapi.Rule{Resource: kind.Plural + "/status", Verbs: []string{"patch"}})
	}
	if webhook {
		rules = append(rules, kubeapi.Rule{Resource: kubeapi.Definitions, Verbs: []string{"get", "patch"}, Names: k.names()})
	}
	if err := k.Account("ruralz-control", rules...).WriteFiles(k.account); err != nil {
		t.Fatal(err)
	}
}

// names are those of the ten definitions, sorted.
func (*kubernetes) names() []string {
	var out []string
	for _, kind := range kubeapi.RuralzKinds() {
		out = append(out, kind.Plural+"."+kind.Group)
	}
	slices.Sort(out)
	return out
}

// pod is the address that the Pod of a replica advertises.
func (k *kubernetes) pod(r *replica) string {
	return net.JoinHostPort(fmt.Sprintf(podHost, slices.Index(k.d.replicas, r)), strconv.Itoa(control.PortPeer))
}

// resolve returns where an address of the cluster's network leads: that of a
// Pod to its replica, and that of the webhook's Service to the next replica
// that is ready.
func (k *kubernetes) resolve(address string) (string, error) {
	host, text, err := net.SplitHostPort(address)
	if err != nil {
		return "", err
	}
	port, err := strconv.Atoi(text)
	if err != nil {
		return "", err
	}
	for i, r := range k.d.replicas {
		if host == fmt.Sprintf(podHost, i) {
			return r.address(port), nil
		}
	}
	if host != webhookHost {
		return "", fmt.Errorf("lookup %s: no such host", host)
	}
	first := int(k.turn.Add(1) % uint64(len(k.d.replicas))) //nolint:gosec // G115: below the number of replicas.
	for i := range k.d.replicas {
		if r := k.d.replicas[(first+i)%len(k.d.replicas)]; r.running.Load() && r.ready() {
			return r.address(port), nil
		}
	}
	return "", fmt.Errorf("dial tcp %s: connect: connection refused", address)
}

// resolve returns where an address leads that a replica, a relay or an operator
// dials.
func (d *deployment) resolve(address string) (string, error) {
	switch {
	case address == peersAddress:
		return d.peers.address(), nil
	case d.kubernetes == nil:
		return address, nil
	default:
		return d.kubernetes.resolve(address)
	}
}

// dial opens a connection of an operator.
func (d *deployment) dial(ctx context.Context, network, address string) (net.Conn, error) {
	address, err := d.resolve(address) //nolint:contextcheck // the harness asks the pods on the test's context.
	if err != nil {
		return nil, err
	}
	var dialer net.Dialer
	return dialer.DialContext(ctx, network, address)
}

// documents returns the documents of a YAML file as JSON.
func documents(t *testing.T, name string, text []byte) []string {
	t.Helper()
	docs, diags, err := profile.Parse(t.Context(), text, 1, name, profile.FormatYAML, profile.Options{})
	if err != nil || len(diags) != 0 {
		t.Fatalf("%s: %v %v", name, diags, err)
	}
	var out []string
	for _, d := range docs {
		var b bytes.Buffer
		if err := profile.EncodeJSON(&b, d.Root, profile.EncodeOptions{Verbatim: true}); err != nil {
			t.Fatal(err)
		}
		out = append(out, b.String())
	}
	return out
}

// crds returns the ruralz-crds.yaml of a release that serves these versions and
// has the objects stored in the first one.
func crds(t *testing.T, versions ...string) []string {
	t.Helper()
	const file = "../../../deploy/crds/ruralz-crds.yaml"
	var out []string
	for _, text := range documents(t, file, readFile(t, file)) {
		definition, err := kubeapi.InVersions(text, versions[0], slices.Sorted(slices.Values(versions))...)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, definition)
	}
	return out
}

// define has an operator apply the ruralz-crds.yaml of a release that serves
// these versions and has the objects stored in the first one, with "kubectl
// apply".
func (k *kubernetes) define(t *testing.T, versions ...string) {
	t.Helper()
	if err := k.Define("kubectl", kubeapi.ClientSide, crds(t, versions...)...); err != nil {
		t.Fatal(err)
	}
}

// apply has a client apply resources of a Bundle, or definitions of
// Environments and Clusters, as objects of the version, such as v1beta1.
func (k *kubernetes) apply(t *testing.T, version, namespace, resources string) {
	t.Helper()
	text := versions.In("ruralz.io/"+version, resources)
	if err := k.Apply("kubectl", namespace, documents(t, "objects.yaml", []byte(text))...); err != nil {
		t.Fatalf("objects in %s: %v", version, err)
	}
}

// conversions returns the names of the definitions by what their
// spec.conversion says, as JSON without the certificates it holds.
func (k *kubernetes) conversions(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, name := range k.names() {
		o, _ := k.Definition(name)
		spec, _ := o["spec"].(map[string]any)
		conversion, _ := spec["conversion"].(map[string]any)
		if webhook, ok := conversion["webhook"].(map[string]any); ok {
			client, _ := webhook["clientConfig"].(map[string]any)
			delete(client, "caBundle")
		}
		b, err := json.Marshal(conversion)
		if err != nil {
			t.Fatal(err)
		}
		out[string(b)] = append(out[string(b)], name)
	}
	return out
}

// standing is how Ruralz Control sees a definition.
type standing struct {
	Name     string   `json:"name"`
	Versions []string `json:"versions"`
	Storage  string   `json:"storage"`
	Webhook  string   `json:"webhook"`
	Status   string   `json:"status"`
	Message  string   `json:"message"`
}

// stand waits until Ruralz Control sees all ten definitions in a status, and
// returns them.
func (d *deployment) stand(t *testing.T, status string) []standing {
	t.Helper()
	return d.stands(t, status, func(s standing) bool { return s.Status == status })
}

// stands waits until Ruralz Control sees all ten definitions as is says, which
// what names, and returns them.
func (d *deployment) stands(t *testing.T, what string, is func(standing) bool) []standing {
	t.Helper()
	var v struct {
		Definitions []standing `json:"customResourceDefinitions"`
	}
	d.clk.until(t, "the definitions to be "+what, 0, func() bool {
		v.Definitions = nil
		d.staff.ops.call(t, http.MethodGet, "/api/v1/sources", nil, &v)
		return len(v.Definitions) == 10 && !slices.ContainsFunc(v.Definitions, func(s standing) bool { return !is(s) })
	})
	return v.Definitions
}

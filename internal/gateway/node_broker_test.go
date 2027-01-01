// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/x509"
	"io"
	"maps"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/builtintest"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
	"github.com/ravindu-rev/ruralz/internal/ulid"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestProcessClientsOfBrokers: the process of the binary has two clients for every message
// broker that an Upstream can name, one to publish with and one to read its event sources,
// so no build refuses one for the lack of a client, and none for any other protocol.
func TestProcessClientsOfBrokers(t *testing.T) {
	p := osProcess()
	for _, protocol := range []v1alpha1.UpstreamProtocol{v1alpha1.UpstreamProtocolKafka, v1alpha1.UpstreamProtocolNATS, v1alpha1.UpstreamProtocolMQTT} {
		if p.brokers[protocol] == nil {
			t.Errorf("the process has no client that publishes to %s", protocol)
		}
		if p.consumers[protocol] == nil {
			t.Errorf("the process has no client that reads from %s", protocol)
		}
	}
	for _, protocol := range slices.Concat(slices.Collect(maps.Keys(p.brokers)), slices.Collect(maps.Keys(p.consumers))) {
		if !brokermsg.IsBroker(protocol) {
			t.Errorf("the process has a client for %s, which is no message broker", protocol)
		}
	}
}

// TestNodeUpstreamOptions: the clients of message brokers sign in with what the registry
// fetches that the Node's Filters run, over its egress guard and its trust roots, and under
// its identity; they have the grace period of a retired snapshot to end, and the values of
// their messages count in its buffer budget. The expressions of a message read a body that the
// CEL compiler of the Node decodes. The Node has a client for the protocols that its process
// gives it one for, and serves no other.
func TestNodeUpstreamOptions(t *testing.T) {
	clk := clocktest.New(epoch())
	filters, err := builtintest.New(builtin.Options{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	guard, err := egress.ParseAllow("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	rt, err := telemetry.New(telemetry.Options{
		Service: telemetry.ServiceGateway, NodeID: "01JNODE", Version: "0.0.0", Stdout: io.Discard, Clock: clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Shutdown(context.WithoutCancel(t.Context())) }()
	n := &node{
		rt: rt, filters: filters, clk: clk, budget: body.NewBudget(1<<20, nil), nodeID: ulid.ULID{1}, noKube: kube.ErrNotInCluster,
		p: process{
			roots:   x509.NewCertPool(),
			brokers: map[v1alpha1.UpstreamProtocol]messaging.Open{v1alpha1.UpstreamProtocolNATS: messagingtest.NewBroker().Open},
		},
	}
	celc := celtest.Compiler(t)
	o := n.upstreamOptions(guard, celc)
	if o.Credentials == nil || !slices.Contains(filters.Components(), filter.Component(o.Credentials)) {
		t.Error("the clients of brokers have no registry of credentials that the Node runs")
	}
	if o.Guard != guard || o.NodeID() != n.nodeID.String() || o.Clock != n.clk || o.Bodies != n.budget || o.Decoder != upstream.Decoder(celc) || o.Grace != retire.DefaultGrace || o.Log == nil {
		t.Errorf("the Upstreams take %+v of the Node", o)
	}
	if o.CredentialTLS == nil || o.CredentialTLS.RootCAs != n.p.roots {
		t.Error("what the clients of brokers sign in with does not come from servers that the roots of the Node vouch for")
	}
	m := upstream.NewManager(o)
	for p, want := range map[v1alpha1.UpstreamProtocol]bool{v1alpha1.UpstreamProtocolNATS: true, v1alpha1.UpstreamProtocolKafka: false} {
		if got := m.HasClient(p); got != want {
			t.Errorf("the Node has a client for %s: %t, want %t", p, got, want)
		}
	}
	n.p.roots = nil
	if o := n.upstreamOptions(guard, celc); o.CredentialTLS != nil {
		t.Errorf("a Node with the system roots gives %+v", o.CredentialTLS)
	}
}

// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// sourcesOf validates a typed Bundle whose Gateway has the event sources, which one Route
// takes, and returns the findings at the Gateway.
func sourcesOf(t *testing.T, ups map[string]v1alpha1.UpstreamSpec, sources ...v1alpha1.EventSource) []string {
	t.Helper()
	gw := &v1alpha1.Gateway{Spec: v1alpha1.GatewaySpec{EventSources: sources}}
	rt := &v1alpha1.Route{Spec: v1alpha1.RouteSpec{Match: v1alpha1.RouteMatch{Topic: "{topic}"}}}
	for _, s := range sources {
		rt.Spec.EventSources = append(rt.Spec.EventSources, s.Name)
	}
	rs := []*hub.Resource{typedResource(v1alpha1.KindGateway, "edge", gw, 1)}
	for _, name := range slices.Sorted(maps.Keys(ups)) {
		rs = append(rs, typedResource(v1alpha1.KindUpstream, name, &v1alpha1.Upstream{Spec: ups[name]}, len(rs)+1))
	}
	rs = append(rs, typedResource(v1alpha1.KindRoute, "orders", rt, len(rs)+1))
	_, ds := stageH(t, newValidator(t, nil), hub.NewBundle(rs), nil, 1)
	var got []string
	for _, d := range ds {
		if d.Resource.Kind == string(v1alpha1.KindGateway) {
			got = append(got, d.Code+" "+d.Path.String()+": "+d.Message)
		}
	}
	return got
}

// at returns an Upstream of protocol with the addresses.
func at(protocol v1alpha1.UpstreamProtocol, addresses ...string) v1alpha1.UpstreamSpec {
	sp := v1alpha1.UpstreamSpec{Protocol: protocol}
	for _, a := range addresses {
		sp.Endpoints = append(sp.Endpoints, v1alpha1.Endpoint{Address: a})
	}
	return sp
}

// TestSourceTopics: a source of nats or mqtt reads at most 1,000 topics, and one of kafka
// any number.
func TestSourceTopics(t *testing.T) {
	t.Parallel()
	ups := map[string]v1alpha1.UpstreamSpec{
		"kafka": at(v1alpha1.UpstreamProtocolKafka, "10.0.0.1:9092"),
		"nats":  at(v1alpha1.UpstreamProtocolNATS, "10.0.0.1:4222"),
		"mqtt":  at(v1alpha1.UpstreamProtocolMQTT, "10.0.0.1:1883"),
	}
	topics := func(prefix string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s%04d", prefix, i)
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		sources []v1alpha1.EventSource
		want    []string
	}{
		{"kafka", []v1alpha1.EventSource{{Name: "a", Upstream: "kafka", Group: "g", Topics: topics("a", 1001)}}, nil},
		{"nats at the limit", []v1alpha1.EventSource{{Name: "a", Upstream: "nats", Group: "g", Stream: "S", Topics: topics("a", 1000)}}, nil},
		{"nats above it", []v1alpha1.EventSource{{Name: "a", Upstream: "nats", Group: "g", Stream: "S", Topics: topics("a", 1001)}}, []string{
			`RZ-CFG-005 spec.eventSources[name=a].topics: event source "a" has 1001 topics, and one of protocol nats reads at most 1000`,
		}},
		{"mqtt at the limit", []v1alpha1.EventSource{
			{Name: "a", Upstream: "mqtt", Group: "g", Topics: topics("a", 1000)},
			{Name: "b", Upstream: "mqtt", Group: "g", Topics: topics("b", 1000)},
		}, nil},
		{"mqtt above it", []v1alpha1.EventSource{{Name: "a", Upstream: "mqtt", Group: "g", Topics: topics("a", 1001)}}, []string{
			`RZ-CFG-005 spec.eventSources[name=a].topics: event source "a" has 1001 topics, and one of protocol mqtt reads at most 1000`,
		}},
	} {
		if got := sourcesOf(t, ups, tc.sources...); !slices.Equal(got, tc.want) {
			t.Errorf("%s: findings %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestSourcesOfOneCluster: two Upstreams are one cluster also by a third one that has an
// Endpoint in common with each. A host in another letter case or with a dot at its end is
// the same one, and so is an IPv4-mapped address.
func TestSourcesOfOneCluster(t *testing.T) {
	t.Parallel()
	ups := map[string]v1alpha1.UpstreamSpec{
		"a": at(v1alpha1.UpstreamProtocolKafka, "kafka-1.shop.svc:9092", "kafka-2.shop.svc:9092"),
		"b": at(v1alpha1.UpstreamProtocolKafka, "10.0.0.4:9092"),
		"c": at(v1alpha1.UpstreamProtocolKafka, "KAFKA-2.shop.svc.:9092", "[::ffff:10.0.0.4]:9092"),
		"d": at(v1alpha1.UpstreamProtocolKafka, "10.0.0.5:9092"),
	}
	source := func(name, topic string) v1alpha1.EventSource {
		return v1alpha1.EventSource{Name: "from-" + name, Upstream: name, Group: "g", Topics: []string{topic}}
	}
	got := sourcesOf(t, ups, source("a", "orders"), source("b", "orders"), source("c", "stock"), source("d", "orders"))
	want := []string{
		`RZ-CFG-005 spec.eventSources[name=from-b].group: event sources "from-a" and "from-b" share the messages of "orders" as one group, so each message goes to either of them`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings %q, want %q", got, want)
	}
}

// TestFetchRoomIsNoSumThatOverflows: sources that fetch the largest number of bytes are
// one finding, at the first.
func TestFetchRoomIsNoSumThatOverflows(t *testing.T) {
	t.Parallel()
	most := v1alpha1.ByteSize(1<<63 - 1)
	ups := map[string]v1alpha1.UpstreamSpec{"kafka": at(v1alpha1.UpstreamProtocolKafka, "10.0.0.1:9092")}
	source := func(name string) v1alpha1.EventSource {
		return v1alpha1.EventSource{Name: name, Upstream: "kafka", Group: name, Topics: []string{"a"}, MaxFetchBytes: &most}
	}
	got := sourcesOf(t, ups, source("a"), source("b"), source("c"))
	if len(got) != 1 || !strings.Contains(got[0], `[name=a].maxFetchBytes: with the maxFetchBytes of event source "a" the kafka sources fetch 9223372036854775807 bytes`) {
		t.Errorf("findings %q, want one at the first source", got)
	}
}

// TestSourceScaleLinear: four times the kafka topics and the Endpoints of event sources
// cost about four times the work.
func TestSourceScaleLinear(t *testing.T) {
	units := func(n int) int {
		gw := &v1alpha1.Gateway{}
		rs := []*hub.Resource{typedResource(v1alpha1.KindGateway, "edge", gw, 1)}
		for i := range n {
			name := fmt.Sprintf("kafka-%04d", i)
			up := at(v1alpha1.UpstreamProtocolKafka, fmt.Sprintf("10.0.%d.%d:9092", i/250, i%250), fmt.Sprintf("10.0.%d.%d:9092", (i+1)/250, (i+1)%250))
			rs = append(rs, typedResource(v1alpha1.KindUpstream, name, &v1alpha1.Upstream{Spec: up}, i+2))
			s := v1alpha1.EventSource{Name: name, Upstream: name, Group: "g"}
			for topic := range 20 {
				s.Topics = append(s.Topics, fmt.Sprintf("t-%d-%d", i, topic))
			}
			gw.Spec.EventSources = append(gw.Spec.EventSources, s)
		}
		v := newValidator(t, func(o *Options) { o.MaxDiagnostics = 1 << 30 })
		b := hub.NewBundle(rs)
		ix := v.index(t.Context(), b, nil, &work{})
		w := &work{}
		l := locator{}
		keep := newKeeper(1 << 30)
		u := &unit{v: v, ix: ix, l: l, w: w, r: rs[0], f: l.newFinder(rs[0], w), out: sink{k: keep}}
		u.eventSources(gw)
		if got := keep.list(); slices.ContainsFunc(got, func(d diag.Diagnostic) bool {
			return !strings.Contains(d.Message, "no Route takes") && !strings.Contains(d.Message, "the kafka sources fetch")
		}) {
			t.Fatalf("other findings:\n%s", diagText(t, got))
		}
		return w.total
	}
	small, large := units(50), units(200)
	if ratio := float64(large) / float64(small); ratio > 4.4 {
		t.Errorf("work units %d for 50 sources and %d for 200: ratio %.2f, want at most 4.4", small, large, ratio)
	}
}

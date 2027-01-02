// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// maxMessageHeaders is how many entries messaging.headers may have.
const maxMessageHeaders = 64

// broker checks what concerns message brokers in an Upstream
// (docs/architecture/07-multi-protocol.md "Validation rules"): messaging belongs to
// the protocols kafka, nats and mqtt, and an Upstream of one of these leaves out
// what their clients do themselves (brokerClient), sets no field of messaging that
// its protocol has no use for (message, messageHeaders), says where a message goes
// that a Route publishes to it, and signs in as its protocol can
// (brokerCredentials). Each is RZ-CFG-005, and credentials in cleartext RZ-CFG-037.
func (u *unit) broker(sp *v1alpha1.UpstreamSpec) {
	m := sp.Messaging
	at := specPath(diag.Field("messaging"))
	if !brokermsg.IsBroker(sp.Protocol) {
		if m != nil {
			u.only(sp, "messaging", "kafka, nats or mqtt", at)
		}
		return
	}
	u.brokerClient(sp)
	if m == nil {
		m = &v1alpha1.Messaging{}
	}
	u.message(sp, m)
	u.messageHeaders(m)
	u.brokerCredentials(sp, m.Credentials)
	if m.Topic != "" || m.TopicExpression != "" || u.f.node(at.Append(diag.Field("topic"))) != nil {
		return
	}
	// An Upstream that only an event source reads from needs no topic.
	if r := u.ix.publishers[u.r.Name]; r != nil {
		entry := u.in(r, specPath(diag.Field("upstreams"), diag.Keyed("name", u.r.Name)))
		u.report(CodeSchema, at, "Route "+quote(r.Name)+" publishes to this Upstream, which says no topic for its messages",
			"set messaging.topic or messaging.topicExpression", []diag.Related{{Location: entry, Message: "published to in"}})
	}
}

// brokerClient checks that a broker Upstream sets nothing that its client does
// itself: it finds the brokers of a cluster, connects to them and balances over
// them, and that of Kafka repeats what failed. Stage G fills in defaults, so a field
// with its default says nothing.
func (u *unit) brokerClient(sp *v1alpha1.UpstreamSpec) {
	unused := func(field, does, hint string, path ...diag.PathElem) {
		u.report(CodeSchema, specPath(path...), field+" has no use with protocol "+string(sp.Protocol)+", whose client "+does, hint, nil)
	}
	const balances = "connects to the brokers and balances over them itself"
	if sp.Discovery != nil {
		unused("discovery", "learns the brokers of a cluster from one of them", "name some of them in endpoints", diag.Field("discovery"))
	}
	for _, e := range sp.Endpoints {
		if other(e.Weight, 1) {
			unused("weight", balances, "", diag.Field("endpoints"), diag.Keyed("address", e.Address), diag.Field("weight"))
		}
	}
	if lb := sp.LoadBalancing; lb != nil && (lb.HashKey != "" || other(lb.Algorithm, v1alpha1.LoadBalancingLeastRequest)) {
		unused("loadBalancing", balances, "", diag.Field("loadBalancing"))
	}
	if checksHealth(sp.HealthCheck) {
		unused("healthCheck", "watches its connections itself", "", diag.Field("healthCheck"))
	}
	if cb := sp.CircuitBreaker; cb != nil {
		if other(cb.MaxConnections, 1024) {
			unused("circuitBreaker.maxConnections", balances, "", diag.Field("circuitBreaker"), diag.Field("maxConnections"))
		}
		if other(cb.MaxPendingRequests, 256) {
			unused("circuitBreaker.maxPendingRequests", balances, "", diag.Field("circuitBreaker"), diag.Field("maxPendingRequests"))
		}
	}
	if sp.Protocol == v1alpha1.UpstreamProtocolKafka && sp.Retries != nil && sp.Retries.RetryOn != "" {
		unused("retries.retryOn", "knows itself what it has to send again", "retries.attempts bounds how often it does",
			diag.Field("retries"), diag.Field("retryOn"))
	}
}

// checksHealth reports whether h asks for more than its defaults do.
func checksHealth(h *v1alpha1.HealthCheck) bool {
	if h == nil {
		return false
	}
	p := h.Passive
	return h.Active != nil || other(h.StallTimeout, v1alpha1.Duration(time.Second)) || other(h.PingTimeout, v1alpha1.Duration(5*time.Second)) ||
		p != nil && (other(p.ConsecutiveErrors, 5) || other(p.EjectionTime, v1alpha1.Duration(30*time.Second)))
}

// other reports whether v holds another value than def, the default that the schema
// gives its field.
func other[T comparable](v *T, def T) bool { return v != nil && *v != def }

// message checks the fields of messaging, but for its headers and credentials
// (docs/architecture/07-multi-protocol.md "Message options"): those that the protocol
// has a use for alone, with another value than their default, a topic that messages of
// the protocol can go to (brokermsg.CheckTopic) and a value of at least one byte.
// The schema admits topic or topicExpression, not both.
func (u *unit) message(sp *v1alpha1.UpstreamSpec, m *v1alpha1.Messaging) {
	at := specPath(diag.Field("messaging"))
	if p := at.Append(diag.Field("topic")); m.Topic != "" || u.f.node(p) != nil {
		if err := brokermsg.CheckTopic(sp.Protocol, m.Topic); err != nil {
			u.report(CodeSchema, p, "messaging.topic "+quote(m.Topic)+": "+err.Error(), "", nil)
		}
	}
	const kafka, nats, mqtt = v1alpha1.UpstreamProtocolKafka, v1alpha1.UpstreamProtocolNATS, v1alpha1.UpstreamProtocolMQTT
	for _, f := range []struct {
		field, name string
		set         bool
		protocol    v1alpha1.UpstreamProtocol
	}{
		{"key", "messaging.key", m.Key != "", kafka},
		{"acks", "messaging.acks leader", m.Acks != nil && *m.Acks == v1alpha1.MessagingAcksLeader, kafka},
		{"compression", "messaging.compression", other(m.Compression, v1alpha1.MessagingCompressionNone), kafka},
		{"partitioner", "messaging.partitioner", other(m.Partitioner, v1alpha1.MessagingPartitionerKeyHash), kafka},
		{"stream", "messaging.stream", m.Stream != "", nats},
		{"retain", "messaging.retain", other(m.Retain, false), mqtt},
	} {
		if f.set && sp.Protocol != f.protocol {
			u.only(sp, f.name, string(f.protocol), at.Append(diag.Field(f.field)))
		}
	}
	if acks := at.Append(diag.Field("acks")); sp.Protocol == nats && m.Stream != "" && m.Acks != nil && *m.Acks == v1alpha1.MessagingAcksNone {
		u.report(CodeSchema, at.Append(diag.Field("stream")), "messaging.stream names the stream that has to store a message, and with acks none nobody tells whether it did",
			"remove stream, or use acks all", []diag.Related{{Location: u.f.path(acks), Message: "acks set in"}})
	}
	if m.MaxValueBytes != nil && *m.MaxValueBytes < 1 {
		u.report(CodeSchema, at.Append(diag.Field("maxValueBytes")), "messaging.maxValueBytes "+strconv.FormatInt(int64(*m.MaxValueBytes), 10)+" is below 1 byte", "", nil)
	}
}

// messageHeaders checks the names of messaging.headers: at most maxMessageHeaders of
// them, each a token that the Node does not write itself
// (brokermsg.CheckHeaderName), and no two that differ in letter case alone, since a
// consumer may read them without regard to it.
func (u *unit) messageHeaders(m *v1alpha1.Messaging) {
	at := specPath(diag.Field("messaging"), diag.Field("headers"))
	if n := len(m.Headers); n > maxMessageHeaders {
		u.report(CodeSchema, at, "messaging.headers has "+strconv.Itoa(n)+" entries, and a message has at most "+strconv.Itoa(maxMessageHeaders)+" of them", "", nil)
	}
	seen := make(map[string]string, len(m.Headers))
	for _, name := range slices.Sorted(maps.Keys(m.Headers)) {
		u.w.charge(1)
		entry := at.Append(diag.Field(name))
		if err := brokermsg.CheckHeaderName(name); err != nil {
			u.report(CodeSchema, entry, "messaging.headers "+quote(name)+": "+err.Error(), "", nil)
			continue
		}
		folded := strings.ToLower(name)
		if first, ok := seen[folded]; ok {
			u.report(CodeSchema, entry, "messaging.headers "+quote(name)+" and "+quote(first)+" differ in letter case alone, and so name one header", "",
				[]diag.Related{{Location: u.f.path(at.Append(diag.Field(first))), Message: quote(first) + " set in"}})
			continue
		}
		seen[folded] = name
	}
}

// brokerCredentials checks how a Node signs in to the brokers of an Upstream
// (docs/architecture/07-multi-protocol.md "Signing in to brokers"), each RZ-CFG-005:
// in a way that the protocol has, with the SASL mechanism of a password for kafka
// alone, and with oauth2 and sigv4 under the rules of the auth.upstream-* Policy type
// that shares their fields, whose injected check reads an Upstream too, and the SASL
// extensions of oauth2 under rules of their own (extensions). Credentials
// never cross a network in cleartext, so without tls every Endpoint is an address of
// the loopback interface (netaddr.HostPort.Loopback), else they are RZ-CFG-037; a Node
// holds each connection to the same rule.
func (u *unit) brokerCredentials(sp *v1alpha1.UpstreamSpec, c *v1alpha1.MessagingCredentials) {
	if c == nil {
		return
	}
	at := specPath(diag.Field("messaging"), diag.Field("credentials"))
	kafka := sp.Protocol == v1alpha1.UpstreamProtocolKafka
	for _, way := range []struct {
		field    string
		set      bool
		protocol v1alpha1.UpstreamProtocol
		rules    v1alpha1.PolicyType
	}{
		{"oauth2", c.OAuth2 != nil, v1alpha1.UpstreamProtocolKafka, v1alpha1.PolicyTypeAuthUpstreamOAuth2},
		{"sigv4", c.SigV4 != nil, v1alpha1.UpstreamProtocolKafka, v1alpha1.PolicyTypeAuthUpstreamSigV4},
		{"token", c.Token != nil, v1alpha1.UpstreamProtocolNATS, ""},
		{"nkey", c.NKey != nil, v1alpha1.UpstreamProtocolNATS, ""},
		{"jwt", c.JWT != nil, v1alpha1.UpstreamProtocolNATS, ""},
	} {
		switch {
		case !way.set:
		case sp.Protocol != way.protocol:
			u.only(sp, "messaging.credentials."+way.field, string(way.protocol), at.Append(diag.Field(way.field)))
		case way.rules != "":
			u.check(way.rules)
		default:
		}
	}
	if kafka && c.OAuth2 != nil {
		u.extensions(at.Append(diag.Field("oauth2"), diag.Field("extensions")), c.OAuth2.Extensions)
	}
	if b := c.Basic; b != nil {
		mechanism := at.Append(diag.Field("basic"), diag.Field("mechanism"))
		switch {
		case kafka && b.Mechanism == "":
			u.report(CodeSchema, mechanism, "messaging.credentials.basic needs a mechanism with protocol kafka, whose brokers check a password by SASL",
				"set the one that the brokers offer: plain, scram-sha-256 or scram-sha-512", nil)
		case !kafka && b.Mechanism != "":
			u.only(sp, "messaging.credentials.basic.mechanism", "kafka", mechanism)
		default:
		}
	}
	if sp.TLS != nil {
		return
	}
	for _, e := range sp.Endpoints {
		u.w.charge(1)
		// An address that does not parse is a finding of its own.
		if to, err := netaddr.ParseHostPort(e.Address); err != nil || to.Loopback() {
			continue
		}
		u.report(CodeCleartext, at, "messaging.credentials would go to endpoint "+quote(e.Address)+" in cleartext, since this Upstream has no tls",
			"set tls; tls: {} verifies the brokers against the system roots", []diag.Related{
				{Location: u.f.path(specPath(diag.Field("endpoints"), diag.Keyed("address", e.Address))), Message: "endpoint set in"},
			})
		return
	}
}

// extensions checks messaging.credentials.oauth2.extensions at a path: at most
// brokermsg.MaxExtensions of them, each one that a Kafka broker reads
// (brokermsg.CheckExtension). A message shows the name of one and never its value.
func (u *unit) extensions(at diag.Path, all map[string]string) {
	if n := len(all); n > brokermsg.MaxExtensions {
		u.report(CodeSchema, at, "messaging.credentials.oauth2.extensions has "+strconv.Itoa(n)+" entries, and a sign-in has at most "+strconv.Itoa(brokermsg.MaxExtensions)+" of them", "", nil)
	}
	for _, name := range slices.Sorted(maps.Keys(all)) {
		u.w.charge(1)
		if err := brokermsg.CheckExtension(name, all[name]); err != nil {
			u.report(CodeSchema, at.Append(diag.Field(name)), "messaging.credentials.oauth2.extensions "+quote(name)+": "+err.Error(), "", nil)
		}
	}
}

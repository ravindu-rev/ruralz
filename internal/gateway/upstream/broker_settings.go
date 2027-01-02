// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// codeCleartext is a credential that would reach a broker in cleartext.
const codeCleartext = "RZ-CFG-037"

// defaultMaxValueBytes is messaging.maxValueBytes when absent.
const defaultMaxValueBytes = 1 << 20

// Messaging are the compiled expressions of Upstream.spec.messaging, each nil
// where the Upstream has none.
type Messaging struct {
	Topic, Key, MessageID expr.Program
	// Headers are those of messaging.headers by the name of the header.
	Headers map[string]expr.Program
	// MaxBodyBytes is limits.maxRequestBodyBytes, which bounds the values that an
	// expression reads in request.body.
	MaxBodyBytes int64
}

// ReadsBody reports whether one of the expressions reads request.body, for which a body
// of a client that says it is JSON has to be strict JSON (snapshot.BodyNeeds.StrictJSON).
func (m *Messaging) ReadsBody() bool {
	reads := func(p expr.Program) bool { return p != nil && p.Refs().RequestBody }
	return reads(m.Topic) || reads(m.Key) || reads(m.MessageID) || slices.ContainsFunc(slices.Collect(maps.Values(m.Headers)), reads)
}

// way is how a client gets to the brokers of an Upstream and signs in there, whether
// it publishes to them or reads from them (docs/architecture/07-multi-protocol.md
// "Signing in to brokers").
type way struct {
	protocol  v1alpha1.UpstreamProtocol
	addresses []string
	// conn holds the bounds of a connection, which has no ping.
	conn        connBounds
	credentials *v1alpha1.MessagingCredentials
	// cleartext is set where the credentials go without TLS, and so to loopback
	// addresses alone (Manager.dialBroker).
	cleartext bool
	// secrets are the references of credentials.
	secrets []secret.Ref
	// route says which ways are one: those with the same protocol, addresses, tls,
	// credentials and timeouts. It names secrets by their references alone.
	route string
}

// brokerSettings is what a kafka, nats or mqtt Upstream has beside the settings
// that every Upstream has (docs/architecture/07-multi-protocol.md "Kafka, NATS
// JetStream and MQTT").
type brokerSettings struct {
	way
	open messaging.Open
	// texts give the topic, the key, the headers and the ID of a message. They
	// are no part of key: a client publishes to any topic.
	texts messageTexts
	// producer is what a client publishes with, but for its Connection, which is
	// made for each client (Manager.connection).
	producer messaging.Producer
	// key says which snapshots share a client that publishes: those whose way and
	// whose producer settings are equal.
	key string
}

// messageTexts are where the texts of a message come from: the topic that the
// configuration names, or expressions over the request.
type messageTexts struct {
	topic                  string
	topicExpr, keyExpr, id expr.Program
	// headers are sorted by name.
	headers []headerExpr
	// readsBody is set where one of the expressions reads request.body, and maxBody is
	// Messaging.MaxBodyBytes.
	readsBody bool
	maxBody   int64
}

// headerExpr is one entry of messaging.headers.
type headerExpr struct {
	name  string
	value expr.Program
}

// publishes reports whether the Upstream has a topic, without which nothing can be
// published to it.
func (b *brokerSettings) publishes() bool { return b.texts.topic != "" || b.texts.topicExpr != nil }

// HasClient reports whether the Node has a client for the message brokers of protocol
// (Options.Brokers).
func (m *Manager) HasClient(protocol v1alpha1.UpstreamProtocol) bool {
	return m.brokers[protocol] != nil
}

// parse converts one Config: that of a broker Upstream where the Node has a
// client for its protocol, and any other one as parseSettings says.
func (m *Manager) parse(c *Config) (settings, error) {
	if c.Upstream == nil {
		return parseSettings(c)
	}
	open := m.brokers[c.Upstream.Spec.Protocol]
	if open == nil {
		return parseSettings(c)
	}
	return parseBroker(c, open)
}

// parseBroker converts the Config of a broker Upstream. Shapes that validation
// rejects first are RZ-CFG-005, and credentials in cleartext RZ-CFG-037.
//
// Kafka's client repeats a batch itself, so a leg to a kafka Upstream is one
// attempt as long as the leg, and retries bounds what the client does
// (docs/architecture/07-multi-protocol.md "Attempts and duplicates").
func parseBroker(c *Config, open messaging.Open) (settings, error) {
	u := c.Upstream
	name, sp := u.Metadata.Name, &u.Spec
	if sp.Discovery != nil || len(sp.Endpoints) == 0 {
		return settings{}, errcode.Errorf(codeSchema, "Upstream %q: a broker Upstream takes endpoints and no discovery", name)
	}
	if _, err := sourceSpec(name, sp); err != nil {
		return settings{}, err
	}
	msg := sp.Messaging
	if msg == nil {
		msg = &v1alpha1.Messaging{}
	}
	b := &brokerSettings{
		way:  way{protocol: sp.Protocol, credentials: msg.Credentials, secrets: secretsOf(msg.Credentials)},
		open: open, texts: textsOf(msg.Topic, c.Messaging),
	}
	if b.texts.topic != "" && b.texts.topicExpr != nil {
		return settings{}, errcode.Errorf(codeSchema, "Upstream %q: messaging takes a topic or a topicExpression", name)
	}
	if b.cleartext = msg.Credentials != nil && sp.TLS == nil; b.cleartext {
		if err := checkLoopback(name, sp.Endpoints); err != nil {
			return settings{}, err
		}
	}
	st := settings{name: name, runtime: cmp.Or(c.Runtime, name), protocol: sp.Protocol, broker: b, res: resilienceConfig(sp, c)}
	st.conn = connBounds{
		connect:   bound(sp.ConnectTimeout, resilience.DefaultConnectTimeout),
		handshake: resilience.DefaultHandshakeTimeout,
	}
	if t := sp.TLS; t != nil {
		st.tls = clientSpec(t)
		st.conn.handshake = bound(t.HandshakeTimeout, resilience.DefaultHandshakeTimeout)
	}
	p := &b.producer
	*p = messaging.Producer{
		Acks:          orDefault(msg.Acks, v1alpha1.MessagingAcksAll),
		MaxValueBytes: int64(orDefault(msg.MaxValueBytes, defaultMaxValueBytes)),
		Compression:   orDefault(msg.Compression, v1alpha1.MessagingCompressionNone),
		Partitioner:   orDefault(msg.Partitioner, v1alpha1.MessagingPartitionerKeyHash),
		Stream:        msg.Stream,
		Retain:        orDefault(msg.Retain, false),
	}
	b.conn = st.conn
	for _, e := range sp.Endpoints {
		b.addresses = append(b.addresses, e.Address)
	}
	if sp.Protocol == v1alpha1.UpstreamProtocolKafka {
		r := &st.res.Retry
		p.Repeats, p.RequestTimeout, p.Timeout = r.Attempts, r.PerTryTimeout, st.res.Timeout
		*r = resilience.RetryConfig{}
	}
	st.poolKey = poolKey(sp.Protocol, v1alpha1.UpstreamHTTPVersionAuto, nil, st.tls, st.conn)
	if err := b.name(st.poolKey); err != nil {
		return settings{}, fmt.Errorf("upstream %q: %w", name, err)
	}
	return st, nil
}

// checkLoopback holds the Endpoints of an Upstream whose credentials go without TLS to
// the loopback interface (docs/architecture/07-multi-protocol.md "Signing in to
// brokers").
func checkLoopback(name string, endpoints []v1alpha1.Endpoint) error {
	for i, e := range endpoints {
		if at, err := netaddr.ParseHostPort(e.Address); err != nil || !at.Loopback() {
			return errcode.Errorf(codeCleartext, "Upstream %q: messaging.credentials need tls, because endpoints[%d] is no loopback address", name, i)
		}
	}
	return nil
}

// name sets route and key of b, where pool stands for the protocol, tls and the bounds
// of a connection. The order of the addresses changes neither.
func (b *brokerSettings) name(pool string) error {
	// The configuration form names secrets and holds none.
	signIn, err := json.Marshal(b.credentials)
	if err != nil {
		return fmt.Errorf("messaging.credentials: %w", err)
	}
	p := &b.producer
	b.route = fmt.Sprintf("%s|%q|%s", pool, slices.Sorted(slices.Values(b.addresses)), signIn)
	b.key = fmt.Sprintf("%s|%s|%d|%s|%s|%q|%t|%d|%s|%s", b.route,
		p.Acks, p.MaxValueBytes, p.Compression, p.Partitioner, p.Stream, p.Retain, p.Repeats, p.RequestTimeout, p.Timeout)
	return nil
}

// textsOf returns where the texts of a message come from.
func textsOf(topic string, x *Messaging) messageTexts {
	t := messageTexts{topic: topic}
	if x == nil {
		return t
	}
	t.topicExpr, t.keyExpr, t.id = x.Topic, x.Key, x.MessageID
	t.readsBody, t.maxBody = x.ReadsBody(), x.MaxBodyBytes
	for _, name := range slices.Sorted(maps.Keys(x.Headers)) {
		t.headers = append(t.headers, headerExpr{name: name, value: x.Headers[name]})
	}
	return t
}

// secretsOf returns the references of c in a fixed order.
func secretsOf(c *v1alpha1.MessagingCredentials) []secret.Ref {
	if c == nil {
		return nil
	}
	var from []*v1alpha1.SecretValue
	if b := c.Basic; b != nil {
		from = append(from, &b.Password)
	}
	if o := c.OAuth2; o != nil {
		from = append(from, o.ClientSecret, o.ServiceAccountKey, o.SubjectToken)
	}
	if s := c.SigV4; s != nil {
		from = append(from, s.SecretAccessKey, s.SessionToken)
	}
	from = append(from, c.Token, c.NKey, c.JWT)
	var refs []secret.Ref
	for _, v := range from {
		if v != nil {
			refs = append(refs, secret.RefOf(v.SecretRef))
		}
	}
	return refs
}

// orDefault returns *v, or def when absent.
func orDefault[T any](v *T, def T) T {
	if v == nil {
		return def
	}
	return *v
}

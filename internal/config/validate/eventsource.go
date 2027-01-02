// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// maxSourceTopics is how many subjects or topic filters an event source of nats or mqtt
// reads (target). One with a wildcard stands for many.
const maxSourceTopics = 1000

// eventSource is one entry of eventSources while it is checked.
type eventSource struct {
	*v1alpha1.EventSource
	at diag.Path
	// upstream is what it reads from, nil without a broker Upstream.
	upstream *hub.Resource
	spec     *v1alpha1.UpstreamSpec
	// reads are those of topics that the protocol has, in the order of the files.
	reads []sourceTopic
}

// sourceTopic is an entry of topics.
type sourceTopic struct {
	text string
	path diag.Path
	loc  diag.Location
}

// eventSources checks the event sources of the Gateway
// (docs/architecture/07-multi-protocol.md "Topic ingress"), every rule RZ-CFG-005: a name
// that no listener has and that a Route names (sourceName), an Upstream that is a message
// broker, the fields that its protocol has a use for (sourceFields), topics that the broker
// takes as those of one source (sourceTopics), a place for poison messages that the source
// does not read itself (sourcePoison), no second source that takes a part of the messages
// (sharedSources), and room for what the kafka sources fetch (fetchRoom).
// The walk reports an Upstream that the Bundle does not have, and the schema a dead-letter
// action without one.
func (u *unit) eventSources(g *v1alpha1.Gateway) {
	sources := make([]eventSource, len(g.Spec.EventSources))
	for i := range sources {
		u.w.charge(1)
		s := &sources[i]
		s.EventSource = &g.Spec.EventSources[i]
		s.at = specPath(diag.Field("eventSources"), diag.Keyed("name", s.Name))
		u.sourceName(s)
		r, sp := u.brokerAt(s.Upstream, s.at.Append(diag.Field("upstream")), "event source "+quote(s.Name)+" reads from")
		if sp != nil {
			s.upstream, s.spec = r, sp
			u.sourceFields(s)
			u.sourceTopics(s)
		}
		u.sourcePoison(s)
	}
	u.sharedSources(sources)
	u.fetchRoom(g, sources)
}

// brokerAt returns the Upstream called name, and nil where the Bundle has none. One that
// is no message broker is a finding at p, where uses says what would use it.
func (u *unit) brokerAt(name string, p diag.Path, uses string) (*hub.Resource, *v1alpha1.UpstreamSpec) {
	r, ok := u.ix.lookup(v1alpha1.KindUpstream, name)
	if !ok {
		return nil, nil
	}
	up, ok := hub.Object[v1alpha1.Upstream](r)
	if !ok || up == nil {
		return nil, nil
	}
	if !brokermsg.IsBroker(up.Spec.Protocol) {
		u.report(CodeSchema, p, uses+" Upstream "+quote(name)+", which has protocol "+string(up.Spec.Protocol)+" and is no message broker",
			"name an Upstream of protocol kafka, nats or mqtt",
			[]diag.Related{{Location: u.in(r, specPath(diag.Field("protocol"))), Message: "protocol set in"}})
		return nil, nil
	}
	return r, &up.Spec
}

// sourceName checks that s has a name of its own among the listeners, whose metric label
// it shares, and that a Route names it, without which all its messages would be poison. A
// Route that names it and has no match.topic takes none either, which the rules of Routes
// report there.
func (u *unit) sourceName(s *eventSource) {
	if _, taken := u.ix.listenerSet[s.Name]; taken {
		listener := specPath(diag.Field("listeners"), diag.Keyed("name", s.Name), diag.Field("name"))
		u.report(CodeSchema, s.at.Append(diag.Field("name")), "event source "+quote(s.Name)+" has the name of a listener, and the metrics of both would be one",
			"give it a name that no listener has", []diag.Related{{Location: u.f.path(listener), Message: "listener declared in"}})
	}
	if _, named := u.ix.named[s.Name]; !named {
		u.report(CodeSchema, s.at.Append(diag.Field("name")), "no Route takes the messages of event source "+quote(s.Name)+", so each of them would be poison",
			"name it in eventSources of a Route with match.topic", nil)
	}
}

// sourceFields checks the fields of s that not every protocol has a use for, each with
// another value than its default, and what the protocol asks of group, stream and
// maxFetchBytes. Stage G fills in defaults, so a field with its default says nothing.
func (u *unit) sourceFields(s *eventSource) {
	const kafka, nats, mqtt = v1alpha1.UpstreamProtocolKafka, v1alpha1.UpstreamProtocolNATS, v1alpha1.UpstreamProtocolMQTT
	protocol := s.spec.Protocol
	for _, f := range []struct {
		field     string
		set       bool
		protocols string
		of        []v1alpha1.UpstreamProtocol
	}{
		{"stream", s.Stream != "", "nats", []v1alpha1.UpstreamProtocol{nats}},
		{"start", other(s.Start, v1alpha1.EventStartLatest), "kafka or nats", []v1alpha1.UpstreamProtocol{kafka, nats}},
		{"maxInFlight", other(s.MaxInFlight, 1), "nats or mqtt", []v1alpha1.UpstreamProtocol{nats, mqtt}},
		{"maxFetchBytes", other(s.MaxFetchBytes, 16<<20), "kafka", []v1alpha1.UpstreamProtocol{kafka}},
	} {
		if f.set && !slices.Contains(f.of, protocol) {
			u.report(CodeSchema, s.at.Append(diag.Field(f.field)),
				f.field+" of an event source applies to protocol "+f.protocols+" only, and Upstream "+quote(s.Upstream)+" has protocol "+string(protocol), "", nil)
		}
	}
	if err := brokermsg.CheckGroup(protocol, s.Group); err != nil {
		u.report(CodeSchema, s.at.Append(diag.Field("group")), "group "+quote(s.Group)+" of event source "+quote(s.Name)+": "+err.Error(), "", nil)
	}
	if protocol == nats {
		switch err := brokermsg.CheckStream(s.Stream); {
		case s.Stream == "":
			u.report(CodeSchema, s.at.Append(diag.Field("stream")), "event source "+quote(s.Name)+" reads from a nats Upstream and names no stream",
				"set stream to the JetStream stream that holds the subjects", nil)
		case err != nil:
			u.report(CodeSchema, s.at.Append(diag.Field("stream")), "stream "+quote(s.Stream)+" of event source "+quote(s.Name)+": "+err.Error(), "", nil)
		}
	}
	if protocol == kafka && s.MaxFetchBytes != nil && *s.MaxFetchBytes < 1 {
		u.report(CodeSchema, s.at.Append(diag.Field("maxFetchBytes")),
			"maxFetchBytes "+strconv.FormatInt(int64(*s.MaxFetchBytes), 10)+" of event source "+quote(s.Name)+" is below 1 byte", "", nil)
	}
}

// sourceTopics checks that the protocol knows each of the topics of s
// (brokermsg.CheckFilter), and for nats that no message is for two of them, since a server
// creates no durable consumer with such subjects. Of two such entries the later in the
// source is the finding. An MQTT broker takes topic filters with messages in common, and
// may send such a message once for each of them. Equal entries are a finding of stage F.
func (u *unit) sourceTopics(s *eventSource) {
	protocol := s.spec.Protocol
	field := s.at.Append(diag.Field("topics"))
	for _, topic := range s.Topics {
		u.w.charge(1)
		p := field.Append(diag.Item(topic))
		if err := brokermsg.CheckFilter(protocol, s.Group, topic); err != nil {
			u.report(CodeSchema, p, "topics "+quote(topic)+" of event source "+quote(s.Name)+": "+err.Error(), "", nil)
			continue
		}
		s.reads = append(s.reads, sourceTopic{text: topic, path: p, loc: u.f.path(p)})
	}
	slices.SortStableFunc(s.reads, func(a, b sourceTopic) int {
		return cmp.Or(strings.Compare(a.loc.File, b.loc.File), cmp.Compare(a.loc.Line, b.loc.Line), cmp.Compare(a.loc.Column, b.loc.Column))
	})
	if protocol == v1alpha1.UpstreamProtocolKafka {
		return
	}
	if len(s.reads) > maxSourceTopics {
		u.report(CodeSchema, field, "event source "+quote(s.Name)+" has "+strconv.Itoa(len(s.reads))+" topics, and one of protocol "+string(protocol)+
			" reads at most "+strconv.Itoa(maxSourceTopics), "a topic with a wildcard stands for many", nil)
		s.reads = nil
		return
	}
	if protocol != v1alpha1.UpstreamProtocolNATS {
		return
	}
	for i, later := range s.reads {
		if first, ok := u.overlap(protocol, s.reads[:i], later.text); ok {
			u.reportAt(CodeSchema, later.path, later.loc, "topics "+quote(later.text)+" and "+quote(first.text)+" of event source "+quote(s.Name)+" can be for one message",
				"name each message once", []diag.Related{{Location: first.loc, Message: quote(first.text) + " set in"}})
		}
	}
}

// overlap returns the first of among that a message to topic, or to a topic that it
// stands for, can be for as well.
func (u *unit) overlap(protocol v1alpha1.UpstreamProtocol, among []sourceTopic, topic string) (sourceTopic, bool) {
	u.w.charge(len(among))
	for _, t := range among {
		if brokermsg.Overlap(protocol, t.text, topic) {
			return t, true
		}
	}
	return sourceTopic{}, false
}

// sourcePoison checks onPoison.upstream: beside action dead-letter alone, and there a
// message broker that says a topic and confirms what it gets, since a message is done once
// its dead letter is there. A topic of its own that the source reads at the same broker
// would bring each dead letter back; one that messaging.topicExpression computes is
// refused when the letter goes out.
func (u *unit) sourcePoison(s *eventSource) {
	p := s.OnPoison
	if p == nil || p.Upstream == "" {
		return
	}
	at := s.at.Append(diag.Field("onPoison"), diag.Field("upstream"))
	if p.Action != v1alpha1.EventPoisonActionDeadLetter {
		u.report(CodeSchema, at, "onPoison.upstream of event source "+quote(s.Name)+" takes dead letters, and its action is "+string(p.Action),
			"remove upstream, or use action dead-letter", nil)
		return
	}
	r, sp := u.brokerAt(p.Upstream, at, "event source "+quote(s.Name)+" sends its dead letters to")
	if sp == nil {
		return
	}
	m := sp.Messaging
	if m == nil {
		m = &v1alpha1.Messaging{}
	}
	messaging := specPath(diag.Field("messaging"))
	if f := u.l.newFinder(r, u.w); m.Topic == "" && m.TopicExpression == "" && f.node(messaging.Append(diag.Field("topic"))) == nil {
		u.report(CodeSchema, at, "event source "+quote(s.Name)+" sends its dead letters to Upstream "+quote(p.Upstream)+", which says no topic for its messages",
			"set messaging.topic or messaging.topicExpression there", []diag.Related{{Location: f.path(messaging), Message: "Upstream declared in"}})
	}
	if m.Acks != nil && *m.Acks == v1alpha1.MessagingAcksNone {
		u.report(CodeSchema, at, "event source "+quote(s.Name)+" sends its dead letters to Upstream "+quote(p.Upstream)+", whose acks none leaves nobody to tell whether one is there",
			"use acks all there", []diag.Related{{Location: u.in(r, messaging.Append(diag.Field("acks"))), Message: "acks set in"}})
	}
	if s.spec == nil || m.Topic == "" || brokermsg.CheckTopic(sp.Protocol, m.Topic) != nil || !hub.SharesBroker(s.spec, sp) {
		return
	}
	if read, ok := u.overlap(sp.Protocol, s.reads, m.Topic); ok {
		u.report(CodeSchema, at, "event source "+quote(s.Name)+" would read its own dead letters: they go to "+quote(m.Topic)+" at a broker where it reads "+quote(read.text),
			"send them to a topic that the source does not read", []diag.Related{
				{Location: u.in(r, messaging.Append(diag.Field("topic"))), Message: "topic set in"},
				{Location: read.loc, Message: "read by"},
			})
	}
}

// groupRead is what a group reads at a broker, where the broker gives each message to one
// member of the group: a stream of nats, since one durable consumer reads it for the
// group, and else a topic.
type groupRead struct {
	broker, group, stream, topic string
}

// what names it in a finding.
func (g *groupRead) what() string {
	if g.stream != "" {
		return "stream " + quote(g.stream)
	}
	return quote(g.topic)
}

// groupReads returns what s reads with its group at broker.
func (s *eventSource) groupReads(broker string) []groupRead {
	if s.spec.Protocol == v1alpha1.UpstreamProtocolNATS {
		if s.Stream == "" {
			return nil
		}
		return []groupRead{{broker: broker, group: s.Group, stream: s.Stream}}
	}
	out := make([]groupRead, len(s.reads))
	for i, t := range s.reads {
		out[i] = groupRead{broker: broker, group: s.Group, topic: t.text}
	}
	return out
}

// sharedSources checks that no two sources read the same with one group at one broker,
// where each would get the messages that the broker happens to give it. Two durable
// consumers of one name are one, whose subjects are those of the first source alone. Two
// topic filters of MQTT are two shared subscriptions, each of which gets the messages that
// both match. Sources read one broker where their Upstreams have an Endpoint in common and
// sign in alike, since with other credentials the topics may be those of another account.
func (u *unit) sharedSources(sources []eventSource) {
	brokers := brokersOf(sources)
	readers := map[groupRead]*eventSource{}
	for i := range sources {
		s := &sources[i]
		if s.spec == nil {
			continue
		}
		u.w.charge(1 + len(s.reads))
		var with *eventSource
		var both groupRead
		for _, g := range s.groupReads(brokers[s.Upstream]) {
			switch reader := readers[g]; {
			case reader == nil:
				readers[g] = s
			case with == nil:
				with, both = reader, g
			}
		}
		if with != nil {
			u.report(CodeSchema, s.at.Append(diag.Field("group")), "event sources "+quote(with.Name)+" and "+quote(s.Name)+" share the messages of "+both.what()+
				" as one group, so each message goes to either of them", "give each source a group of its own, or make one source of both",
				[]diag.Related{{Location: u.f.path(with.at.Append(diag.Field("group"))), Message: "the same group set in"}})
		}
	}
}

// brokersOf returns for the Upstream of each source a name of the broker behind it: one
// name for all Upstreams of a protocol that have an Endpoint in common and sign in alike.
func brokersOf(sources []eventSource) map[string]string {
	parent := map[string]string{}
	root := func(name string) string {
		for parent[name] != name {
			parent[name] = parent[parent[name]]
			name = parent[name]
		}
		return name
	}
	at := map[string]string{} // the first Upstream with an address
	for i := range sources {
		s := &sources[i]
		if s.spec == nil || parent[s.Upstream] != "" {
			continue
		}
		parent[s.Upstream] = s.Upstream
		signIn := signInOf(s.spec)
		for _, e := range s.spec.Endpoints {
			key := string(s.spec.Protocol) + "\x00" + hub.CanonicalAddress(e.Address) + "\x00" + signIn
			if first, ok := at[key]; ok {
				parent[root(s.Upstream)] = root(first)
			} else {
				at[key] = s.Upstream
			}
		}
	}
	for name := range parent {
		parent[name] = root(name)
	}
	return parent
}

// signInOf returns a text that two Upstreams of one broker share when a Node signs in to
// it alike for both: by the same credentials and the same client certificate.
func signInOf(sp *v1alpha1.UpstreamSpec) string {
	var in struct {
		Credentials *v1alpha1.MessagingCredentials
		Certificate *v1alpha1.SecretValue
	}
	if sp.Messaging != nil {
		in.Credentials = sp.Messaging.Credentials
	}
	if sp.TLS != nil {
		in.Certificate = sp.TLS.ClientCertificate
	}
	text, _ := json.Marshal(in) // Nothing in it fails to marshal.
	return string(text)
}

// fetchRoom checks that what the kafka sources fetch together leaves the other bodies of
// a Node room: at most a quarter of limits.maxBufferedBytes, out of which each source
// takes its maxFetchBytes when it starts. The finding is at the source that passes it.
func (u *unit) fetchRoom(g *v1alpha1.Gateway, sources []eventSource) {
	buffered := setting{value: u.v.defaults.maxBuffered}
	if l := g.Spec.Limits; l != nil && l.MaxBufferedBytes != nil {
		buffered = gatewaySetting(u.f, int64(*l.MaxBufferedBytes), "limits", "maxBufferedBytes")
	}
	share, total := buffered.value/4, int64(0)
	for i := range sources {
		s := &sources[i]
		if s.spec == nil || s.spec.Protocol != v1alpha1.UpstreamProtocolKafka {
			continue
		}
		fetch := int64(16 << 20)
		if s.MaxFetchBytes != nil {
			fetch = max(int64(*s.MaxFetchBytes), 0)
		}
		if total <= share && fetch > share-total {
			u.report(CodeSchema, s.at.Append(diag.Field("maxFetchBytes")), "with the maxFetchBytes of event source "+quote(s.Name)+" the kafka sources fetch "+
				strconv.FormatInt(addBytes(total, fetch), 10)+" bytes, more than the "+strconv.FormatInt(share, 10)+" bytes that they may take, 25% of limits.maxBufferedBytes ("+
				strconv.FormatInt(buffered.value, 10)+")", "lower maxFetchBytes or raise maxBufferedBytes", buffered.related("maxBufferedBytes set in"))
		}
		total = addBytes(total, fetch)
	}
}

// addBytes returns a + b, and the largest number where that is larger.
func addBytes(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

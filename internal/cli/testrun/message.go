// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// A message case is a message of an event source (docs/reference/01-cli-and-api-surface.md
// "Message cases"): the launched ruralzd takes it in the place of one that the source read
// from its broker, tries it, and says what became of it.

// messageRequest is what the request of a message case says of its message, beside the
// topic, the headers and the value.
type messageRequest struct {
	// node is the request in the case file: the Bundle says what the message may have, and
	// with this a problem has its place.
	node *tree.Node
	// source is the name of the event source, empty for the only one of the Bundle, and to
	// is that source once address has found it.
	source string
	to     *eventSource
	// key and id are nil for a message without them.
	key, id *string
	// time is zero for the time at which the case runs.
	time time.Time
	// null is true for a record of Kafka without a value.
	null bool
}

// messageExpect is what a message case expects to become of its message, each nil without
// its member.
type messageExpect struct {
	// result is one of results.
	result string
	// code is the RZ code of the last attempt, empty for one without a code.
	code     *string
	attempts *int
	letter   *letterExpect
}

// letterExpect is what a message case expects of the dead letter: nil fields are unchecked.
type letterExpect struct {
	topic, key   *string
	headers      []header
	json         any
	hasJSON      bool
	bodyContains *string
}

// results are what can become of a message, done first, and then the words of
// onPoison.action.
func results() []string {
	return []string{adminapi.TestDone, adminapi.TestDeadLetter, adminapi.TestSkip, adminapi.TestPause}
}

// messageRequest decodes m, a member of the request of a message case that is for this
// protocol alone; false is for one that it does not have.
func (d decoder) messageRequest(m tree.Member, r *messageRequest) bool {
	switch m.Key {
	case "source":
		r.source = d.str(m, true)
	case "key":
		r.key = d.field(m)
	case "id":
		if v := d.str(m, true); v != "" {
			r.id = &v
		}
	case "time":
		t, err := time.Parse(time.RFC3339, m.Value.Text)
		if m.Value.Kind != tree.KindString || err != nil {
			d.fail(m.Value.Pos, "time must be a time of RFC 3339, such as 2027-01-31T08:00:00Z")
			break
		}
		r.time = t
	case "null":
		if r.null = m.Value.Kind == tree.KindBool && m.Value.Bool; !r.null {
			d.fail(m.Value.Pos, "null must be true")
		}
	default:
		return false
	}
	return true
}

// messageExpect decodes m, a member of the expect of a message case; false is for one that
// it does not have.
func (d decoder) messageExpect(m tree.Member, e *messageExpect) bool {
	switch m.Key {
	case "result":
		if e.result = m.Value.Text; m.Value.Kind != tree.KindString || !slices.Contains(results(), e.result) {
			d.fail(m.Value.Pos, "result must be %s", joinWords(results(), "or"))
		}
	case "code":
		e.code = d.field(m)
		if e.code == nil || *e.code == "" {
			break
		}
		if _, ok := errcode.Lookup(*e.code); !ok {
			d.fail(m.Value.Pos, `code must be an RZ code, or "" for an answer without one`)
		}
	case "attempts":
		if n, ok := d.integer(m, 0, math.MaxInt32); ok {
			e.attempts = &n
		}
	case "deadLetter":
		e.letter = d.letter(m.Value)
	default:
		return false
	}
	return true
}

// letter decodes the expectations of a dead letter: at least one.
func (d decoder) letter(n *tree.Node) *letterExpect {
	if n.Kind != tree.KindMap || len(n.Members) == 0 {
		d.fail(n.Pos, "deadLetter must be an object with any of topic, key, headers, json and bodyContains")
		return nil
	}
	e := &letterExpect{}
	for _, m := range n.Members {
		switch m.Key {
		case "topic":
			if v := d.str(m, true); v != "" {
				e.topic = &v
			}
		case "key":
			e.key = d.field(m)
		case "headers":
			e.headers = d.letterHeaders(m.Value)
		case "json":
			e.json, e.hasJSON = m.Value.JSONValue(), true
		case "bodyContains":
			e.bodyContains = d.field(m)
		default:
			d.fail(m.KeyPos, "unknown field %q", m.Key)
		}
	}
	return e
}

// letterHeaders decodes the headers expected of a dead letter. Their names are what the
// protocol of the letter allows, which need not be tokens of HTTP.
func (d decoder) letterHeaders(n *tree.Node) []header {
	if n.Kind != tree.KindMap {
		d.fail(n.Pos, "headers must be an object")
		return nil
	}
	out := make([]header, 0, len(n.Members))
	for _, m := range n.Members {
		if m.Value.Kind != tree.KindString {
			d.fail(m.Value.Pos, "header %q must be a string", m.Key)
			continue
		}
		out = append(out, header{name: m.Key, value: m.Value.Text})
	}
	return out
}

// message checks the message case n as a whole, as far as its file alone says what it may
// hold; address does the rest.
func (d decoder) message(n *tree.Node, c *testCase) {
	c.req.message.node, _ = n.Get("request")
	e := &c.exp.message
	if e.result == "" {
		e.result = adminapi.TestDone
	}
	if e.letter != nil && e.result != adminapi.TestDeadLetter {
		expect, _ := n.Get("expect")
		d.fail(place(expect, "deadLetter"), "deadLetter needs the result %s", adminapi.TestDeadLetter)
	}
}

// eventSource is an event source of the Bundle, as far as a message case has to know it.
type eventSource struct {
	name     string
	protocol v1alpha1.UpstreamProtocol
	topics   []string
}

// eventSources returns the event sources of b in their order.
func eventSources(b *hub.Bundle) []eventSource {
	gw := b.Gateway()
	if gw == nil {
		return nil
	}
	out := make([]eventSource, 0, len(gw.Spec.EventSources))
	for _, s := range gw.Spec.EventSources {
		src := eventSource{name: s.Name, topics: s.Topics}
		if u, ok := b.Upstream(s.Upstream); ok {
			src.protocol = u.Spec.Protocol
		}
		out = append(out, src)
	}
	return out
}

// sourceNames lists the names of sources as a sentence does.
func sourceNames(sources []eventSource) string {
	names := make([]string, 0, len(sources))
	for _, s := range sources {
		names = append(names, s.name)
	}
	return joinWords(names, "and")
}

// reads reports whether the source reads topic.
func (s *eventSource) reads(topic string) bool {
	return slices.ContainsFunc(s.topics, func(t string) bool { return brokermsg.Overlap(s.protocol, t, topic) })
}

// address finds the event source of each message case of files among sources, and returns
// as problems what that one cannot read.
func address(files []*caseFile, sources []eventSource) problems {
	var probs problems
	for _, f := range files {
		d := decoder{file: f.path, probs: &probs}
		for _, c := range f.cases {
			if c.protocol != protocolMessage {
				continue
			}
			if s := d.sourceOf(c, sources); s != nil {
				c.req.message.to = s
				d.readable(c, s)
			}
		}
	}
	return probs
}

// sourceOf returns the event source to which the message of c goes: the one it names, or
// the only one there is.
func (d decoder) sourceOf(c *testCase, sources []eventSource) *eventSource {
	name := c.req.message.source
	i := 0
	switch {
	case len(sources) == 0:
		d.fail(c.pos, "protocol message needs an event source, and the Bundle has none")
		return nil
	case name != "":
		if i = slices.IndexFunc(sources, func(s eventSource) bool { return s.name == name }); i < 0 {
			d.fail(place(c.req.message.node, "source"), "the Bundle has no event source %q, only %s", name, sourceNames(sources))
			return nil
		}
	case len(sources) > 1:
		d.fail(c.req.pos, "source is required: the Bundle has the event sources %s", sourceNames(sources))
		return nil
	}
	return &sources[i]
}

// readable reports what the message of c has that the source s cannot read of its broker.
func (d decoder) readable(c *testCase, s *eventSource) {
	r := &c.req.message
	if err := brokermsg.CheckTopic(s.protocol, c.req.topic); err != nil {
		d.fail(place(r.node, "topic"), "topic %q: %v", c.req.topic, err)
	} else if !s.reads(c.req.topic) {
		d.fail(place(r.node, "topic"), "topic %q: the event source %s does not read it", c.req.topic, s.name)
	}
	kafka, nats := v1alpha1.UpstreamProtocolKafka, v1alpha1.UpstreamProtocolNATS
	for _, m := range []struct {
		name  string
		set   bool
		takes []v1alpha1.UpstreamProtocol
	}{
		{"key", r.key != nil, []v1alpha1.UpstreamProtocol{kafka}},
		{"null", r.null, []v1alpha1.UpstreamProtocol{kafka}},
		{"time", !r.time.IsZero(), []v1alpha1.UpstreamProtocol{kafka, nats}},
	} {
		if !m.set || slices.Contains(m.takes, s.protocol) {
			continue
		}
		names := make([]string, 0, len(m.takes))
		for _, p := range m.takes {
			names = append(names, string(p))
		}
		d.fail(place(r.node, m.name), "%s is for event sources of %s, and %s is one of %s", m.name, joinWords(names, "and"), s.name, s.protocol)
	}
	headers, ok := r.node.Get("headers")
	if ok {
		d.carried(headers, s.protocol)
	}
	if r.id == nil {
		return
	}
	id := brokermsg.IDHeader(s.protocol)
	if err := brokermsg.CheckHeader(s.protocol, id, *r.id); err != nil {
		d.fail(place(r.node, "id"), "id: %v", err)
	}
	if headers == nil {
		return
	}
	for _, m := range headers.Members {
		if strings.EqualFold(m.Key, id) {
			d.fail(m.KeyPos, "header %q is set by id", m.Key)
		}
	}
}

// prepareMessage reads the files of the message case c and makes its message.
func (t *target) prepareMessage(c *testCase) (*prepared, error) {
	p := &prepared{testCase: c, clock: t.clock, held: t.held, deliver: t.deliver}
	r := &c.req.message
	headers, typ, err := p.messageFields(r.to.protocol)
	if err != nil {
		return nil, err
	}
	body, err := p.payload()
	if err != nil {
		return nil, err
	}
	m := &adminapi.TestMessage{Source: r.to.name, Topic: c.req.topic, Value: body, ContentType: typ, Time: r.time}
	if body == nil && !r.null {
		m.Value = []byte{}
	}
	if r.key != nil {
		m.Key = []byte(*r.key)
	}
	for _, h := range headers {
		m.Headers = append(m.Headers, adminapi.TestHeader{Name: h.name, Value: []byte(h.value)})
	}
	if r.id != nil {
		m.Headers = append(m.Headers, adminapi.TestHeader{Name: brokermsg.IDHeader(r.to.protocol), Value: []byte(*r.id)})
	}
	p.message = m
	return p, nil
}

// hand runs a message case: the event source takes the message and tries it, and the case
// checks what became of it.
func (p *prepared) hand(ctx context.Context) []string {
	m := *p.message
	if m.Time.IsZero() && p.req.message.to.protocol != v1alpha1.UpstreamProtocolMQTT {
		m.Time = p.clock.Now()
	}
	var last *adminapi.TestOutcome
	err := p.deliver(ctx, &m, func(o adminapi.TestOutcome) { last = &o })
	if err == nil {
		err = ended(ctx)
	}
	switch {
	case err != nil:
		return append([]string{p.noResult(ctx, last, err)}, p.letterFault(last)...)
	case last.Result == adminapi.TestBack:
		return []string{"no result: the event source gave the message back after " + attemptsOf(last)}
	default:
		return p.checkOutcome(last)
	}
}

// noResult is the failure of a run that ended with err before the message did: once its time
// is up, what the message was waiting for, which last says, nil where no attempt has ended.
func (p *prepared) noResult(ctx context.Context, last *adminapi.TestOutcome, err error) string {
	if !timedOut(ctx) {
		return "no result: " + p.secrets.hide(err.Error())
	}
	text := "no result within " + bound()
	switch {
	case last == nil:
		return text + ": the first attempt has not ended"
	case last.Held:
		return text + ": the message is held back after " + attemptsOf(last) + answerOf(last)
	default:
		return text + " after " + attemptsOf(last) + ", the last" + answerOf(last)
	}
}

// attemptsOf says how many attempts o has.
func attemptsOf(o *adminapi.TestOutcome) string {
	if o.Attempts == 1 {
		return "1 attempt"
	}
	return strconv.Itoa(o.Attempts) + " attempts"
}

// answerOf says how the attempt of o ended, in words that follow what it is said of.
func answerOf(o *adminapi.TestOutcome) string {
	switch {
	case o.Status != 0 && o.Code != "":
		return fmt.Sprintf(" with status %d and code %s", o.Status, o.Code)
	case o.Status != 0:
		return fmt.Sprintf(" with status %d", o.Status)
	case o.Code != "":
		return " with code " + o.Code
	default:
		return " without an answer"
	}
}

// letterFault says why the message of o, nil for one that nothing was said of, is no dead
// letter; nothing where that is not what it waits for or ended with.
func (p *prepared) letterFault(o *adminapi.TestOutcome) []string {
	if o == nil || o.LetterCode == "" && o.LetterDetail == "" {
		return nil
	}
	text := "the dead letter failed"
	if o.LetterCode != "" {
		text += " with code " + o.LetterCode
	}
	if o.LetterDetail != "" {
		text += ": " + p.secrets.hide(o.LetterDetail)
	}
	return []string{text}
}

// checkOutcome returns the failures of o: another result than the expected one, with how the
// last attempt and a dead letter failed, or else what else differs.
func (p *prepared) checkOutcome(o *adminapi.TestOutcome) []string {
	e := &p.exp.message
	if o.Result != e.result {
		differs := fmt.Sprintf("result %s%s after %s, want %s", o.Result, answerOf(o), attemptsOf(o), e.result)
		return append([]string{differs}, p.letterFault(o)...)
	}
	var fails []string
	if p.exp.status != 0 && o.Status != p.exp.status {
		fails = append(fails, fmt.Sprintf("status %d, want %d", o.Status, p.exp.status))
	}
	if e.code != nil && *e.code != o.Code {
		fails = append(fails, "code "+orNone(o.Code)+", want "+orNone(*e.code))
	}
	if e.attempts != nil && *e.attempts != o.Attempts {
		fails = append(fails, fmt.Sprintf("attempts %d, want %d", o.Attempts, *e.attempts))
	}
	if e.letter == nil {
		return fails
	}
	if o.DeadLetter == nil {
		return append(fails, "deadLetter missing")
	}
	return append(fails, p.checkLetter(o.DeadLetter)...)
}

// orNone returns code, or none for an empty one.
func orNone(code string) string {
	if code == "" {
		return "none"
	}
	return code
}

// checkLetter returns the failures of the dead letter l. A header is the values of that name,
// in any letter case, joined by ", ", as the header of a response is.
func (p *prepared) checkLetter(l *adminapi.TestLetter) []string {
	e := p.exp.message.letter
	var fails []string
	if e.topic != nil && *e.topic != l.Topic {
		fails = append(fails, fmt.Sprintf("deadLetter topic is %q, want %q", p.secrets.hide(l.Topic), *e.topic))
	}
	switch {
	case e.key == nil || l.Key != nil && *e.key == string(l.Key):
	case l.Key == nil:
		fails = append(fails, fmt.Sprintf("deadLetter key missing, want %q", *e.key))
	default:
		fails = append(fails, fmt.Sprintf("deadLetter key is %q, want %q", p.secrets.hide(string(l.Key)), *e.key))
	}
	for _, w := range e.headers {
		var values []string
		for _, h := range l.Headers {
			if strings.EqualFold(h.Name, w.name) {
				values = append(values, string(h.Value))
			}
		}
		switch v := strings.Join(values, ", "); {
		case values == nil:
			fails = append(fails, fmt.Sprintf("deadLetter header %s missing, want %q", w.name, w.value))
		case v != w.value:
			fails = append(fails, fmt.Sprintf("deadLetter header %s is %q, want %q", w.name, p.secrets.hide(v), w.value))
		}
	}
	if e.hasJSON {
		if got, ok := oneJSON(l.Value); ok {
			fails = append(fails, p.secrets.subset("deadLetter.json", e.json, got)...)
		} else {
			fails = append(fails, "deadLetter body is not one JSON value")
		}
	}
	if e.bodyContains != nil && !bytes.Contains(l.Value, []byte(*e.bodyContains)) {
		fails = append(fails, fmt.Sprintf("deadLetter body does not contain %q", *e.bodyContains))
	}
	return fails
}

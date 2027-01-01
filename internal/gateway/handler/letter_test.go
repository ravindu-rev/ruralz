// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/listener"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// mailbox is a snapshot.LetterLegs that keeps the letters it gets.
type mailbox struct {
	to      []string
	letters []*snapshot.Letter
	// final and err are its answer, and during runs before that.
	final  bool
	err    error
	during func(ctx context.Context)
}

func (m *mailbox) PublishLetter(ctx context.Context, upstream string, l *snapshot.Letter) (bool, error) {
	m.to, m.letters = append(m.to, upstream), append(m.letters, l)
	if m.during != nil {
		m.during(ctx)
	}
	return m.final, m.err
}

// sourceOf returns the event source orders of protocol p, whose poison messages go to the
// Upstream rejected.
func sourceOf(p v1alpha1.UpstreamProtocol) []*snapshot.EventSource {
	return []*snapshot.EventSource{{Name: "orders", Protocol: p, OnPoison: v1alpha1.EventPoisonActionDeadLetter, DeadLetters: "rejected"}}
}

// letterOf returns m, a message of the source orders, as a dead letter after its third
// attempt, which a 404 of an Upstream has ended.
func letterOf(p v1alpha1.UpstreamProtocol, m ingress.Message) *ingress.Letter {
	return &ingress.Letter{
		Arrival: &ingress.Arrival{
			Message: &m, Listener: "orders", Scheme: string(p), Attempt: 3, Fits: func(s *snapshot.Snapshot) bool { return s.EventSources["orders"] != nil },
		},
		Ending: ingress.Ending{Status: 404},
		Hold:   func() func() { return func() {} },
	}
}

// TestLetter checks what the Upstream gets of a poison message: the message as it came,
// which nobody changes, with its ID, and what became of it.
func TestLetter(t *testing.T) {
	headers := []messaging.Header{{Name: "a b", Value: "\x00"}, {Name: "ruralz-message-id", Value: "id-1"}}
	for _, tc := range []struct {
		name    string
		p       v1alpha1.UpstreamProtocol
		m       ingress.Message
		ending  ingress.Ending
		attempt int
		want    messaging.Message
		notes   string
	}{
		{
			"a record", v1alpha1.UpstreamProtocolKafka,
			ingress.Message{Topic: "orders.created", Key: []byte("7"), Value: []byte("v"), Headers: headers, Position: "orders.created/3/17"},
			ingress.Ending{Status: 413, Code: "RZ-RT-003"},
			1,
			messaging.Message{Key: []byte("7"), Value: []byte("v"), Headers: headers, ID: "id-1"},
			"source:orders topic:orders.created attempts:1 position:orders.created/3/17 code:RZ-RT-003 status:413",
		},
		{
			"a record without a value", v1alpha1.UpstreamProtocolKafka,
			ingress.Message{Topic: "t", Position: "t/0/1"},
			ingress.Ending{Status: 404},
			3,
			messaging.Message{Null: true, ID: "t/0/1"},
			"source:orders topic:t attempts:3 position:t/0/1 status:404",
		},
		{
			"a record of no bytes", v1alpha1.UpstreamProtocolKafka,
			ingress.Message{Topic: "t", Key: []byte{}, Value: []byte{}},
			ingress.Ending{Status: 404},
			3,
			messaging.Message{Key: []byte{}, Value: []byte{}},
			"source:orders topic:t attempts:3 status:404",
		},
		{
			"a message of nats without a value", v1alpha1.UpstreamProtocolNATS,
			ingress.Message{Topic: "orders.created", Position: "ORDERS/9"},
			ingress.Ending{},
			2,
			messaging.Message{ID: "ORDERS/9"},
			"source:orders topic:orders.created attempts:2 position:ORDERS/9",
		},
		{
			"a message of mqtt that had no attempt", v1alpha1.UpstreamProtocolMQTT,
			ingress.Message{Topic: "a/b", Value: []byte("v"), ContentType: "text/csv"},
			ingress.Ending{Status: 431, Code: "RZ-RT-002"},
			0,
			messaging.Message{Value: []byte("v")},
			"source:orders topic:a/b attempts:0 code:RZ-RT-002 status:431",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, box := newKit(t), &mailbox{}
			snap := k.publish(handlertest.Spec{EventSources: sourceOf(tc.p), Letters: box})
			l := letterOf(tc.p, tc.m)
			l.Ending, l.Attempt = tc.ending, tc.attempt
			if got := k.h.Send(t.Context(), l); got != (ingress.LetterEnding{Result: ingress.LetterSent}) {
				t.Fatalf("Send = %+v", got)
			}
			if len(box.letters) != 1 || box.to[0] != "rejected" {
				t.Fatalf("%d letters went to %v", len(box.letters), box.to)
			}
			got := box.letters[0]
			var notes []string
			for _, n := range got.Notes {
				notes = append(notes, strings.TrimPrefix(n.Name, "ruralz-dead-letter-")+":"+n.Value)
			}
			if !reflect.DeepEqual(*got.Message, tc.want) || got.ContentType != tc.m.ContentType || strings.Join(notes, " ") != tc.notes {
				t.Errorf("the letter is %+v with the content type %q and the notes %v", *got.Message, got.ContentType, notes)
			}
			if !reflect.DeepEqual(*l.Message, tc.m) {
				t.Errorf("the message is %+v now", *l.Message)
			}
			if got.Hold == nil || pins(snap) != 0 || k.units.InUse() != 0 || len(k.alog.Records()) != 0 {
				t.Errorf("%d pins and %d in-flight units are left, with %d access records", pins(snap), k.units.InUse(), len(k.alog.Records()))
			}
		})
	}
}

// TestLetterSaysWhatIsRead checks that the Upstream hears which topics the source reads
// where the letter could come back to it, and only there.
func TestLetterSaysWhatIsRead(t *testing.T) {
	for _, returns := range []bool{true, false} {
		k, box := newKit(t), &mailbox{}
		sources := sourceOf(v1alpha1.UpstreamProtocolNATS)
		sources[0].Topics, sources[0].Returns = []string{"orders.>"}, returns
		var want []string
		if returns {
			want = sources[0].Topics
		}
		k.publish(handlertest.Spec{EventSources: sources, Letters: box})
		if got := k.h.Send(t.Context(), letterOf(v1alpha1.UpstreamProtocolNATS, ingress.Message{})); got.Result != ingress.LetterSent {
			t.Fatalf("Send = %+v", got)
		}
		if got := box.letters[0].Read; !slices.Equal(got, want) {
			t.Errorf("Read = %v with Returns %t, want %v", got, returns, want)
		}
	}
}

// TestLetterTaken checks that the Upstream hands the letter to whoever takes it in the place
// of a broker, with the name of that Upstream, and that no other letter has one who does.
func TestLetterTaken(t *testing.T) {
	k, box := newKit(t), &mailbox{}
	k.publish(handlertest.Spec{EventSources: sourceOf(v1alpha1.UpstreamProtocolNATS), Letters: box})
	var got []ingress.Taken
	taken, sent := letterOf(v1alpha1.UpstreamProtocolNATS, ingress.Message{}), letterOf(v1alpha1.UpstreamProtocolNATS, ingress.Message{})
	taken.Take = func(l *ingress.Taken) { got = append(got, *l) }
	for _, l := range []*ingress.Letter{taken, sent} {
		if end := k.h.Send(t.Context(), l); end.Result != ingress.LetterSent {
			t.Fatalf("Send = %+v", end)
		}
	}
	if len(box.letters) != 2 || box.letters[0].Take == nil || box.letters[1].Take != nil {
		t.Fatalf("the Upstream got %+v, want the first letter with one who takes it", box.letters)
	}
	m := &messaging.Message{Topic: "orders.dead"}
	box.letters[0].Take(v1alpha1.UpstreamProtocolKafka, m)
	if want := []ingress.Taken{{Upstream: "rejected", Protocol: v1alpha1.UpstreamProtocolKafka, Message: m}}; !slices.Equal(got, want) {
		t.Errorf("taken are %+v, want %+v", got, want)
	}
}

// TestLetterResults checks what each end of the leg means for the message.
func TestLetterResults(t *testing.T) {
	cause := errors.New("no")
	away := &upstream.LegError{Upstream: "rejected", Kind: resilience.KindConnect, Err: cause}
	unmade := fmt.Errorf("snapshot: %w", &upstream.LegError{Upstream: "rejected", Err: cause, Detail: "messaging.key: no"})
	leg := &upstream.LegError{Upstream: "rejected", Err: errcode.Wrap("RZ-RT-015", cause), Detail: "messaging.key: the expression fails for this request"}
	for _, tc := range []struct {
		name  string
		final bool
		err   error
		want  ingress.LetterEnding
	}{
		{"confirmed", false, nil, ingress.LetterEnding{Result: ingress.LetterSent}},
		{"not now", false, cause, ingress.LetterEnding{Result: ingress.LetterHeld, Upstream: "rejected", Err: cause}},
		{"never", true, cause, ingress.LetterEnding{Result: ingress.LetterRefused, Upstream: "rejected", Err: cause}},
		{"with an error kind", false, away, ingress.LetterEnding{Result: ingress.LetterHeld, Upstream: "rejected", Err: away, Kind: resilience.KindConnect}},
		{"with a detail", true, unmade, ingress.LetterEnding{Result: ingress.LetterRefused, Upstream: "rejected", Err: unmade, Detail: "messaging.key: no"}},
		{"never, for a field of the Upstream", true, leg, ingress.LetterEnding{Result: ingress.LetterRefused, Upstream: "rejected", Err: leg, Detail: leg.Detail}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := newKit(t)
			k.publish(handlertest.Spec{EventSources: sourceOf(v1alpha1.UpstreamProtocolNATS), Letters: &mailbox{final: tc.final, err: tc.err}})
			if got := k.h.Send(t.Context(), letterOf(v1alpha1.UpstreamProtocolNATS, ingress.Message{})); got != tc.want {
				t.Errorf("Send = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestLetterSuperseded checks that no letter goes out for a source that the current
// Revision does not have as the message fits it, or that does something else with poison.
func TestLetterSuperseded(t *testing.T) {
	skips := sourceOf(v1alpha1.UpstreamProtocolNATS)
	skips[0].OnPoison = v1alpha1.EventPoisonActionSkip
	for _, tc := range []struct {
		name    string
		sources []*snapshot.EventSource
		fits    bool
	}{
		{"no Revision", nil, true},
		{"no source", []*snapshot.EventSource{}, true},
		{"another source of that name", sourceOf(v1alpha1.UpstreamProtocolNATS), false},
		{"no dead letters any more", skips, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, box := newKit(t), &mailbox{}
			if tc.sources != nil {
				k.publish(handlertest.Spec{EventSources: tc.sources, Letters: box})
			}
			l := letterOf(v1alpha1.UpstreamProtocolNATS, ingress.Message{})
			l.Fits = func(*snapshot.Snapshot) bool { return tc.fits }
			if got := k.h.Send(t.Context(), l); got != (ingress.LetterEnding{Result: ingress.LetterSuperseded}) || len(box.letters) != 0 {
				t.Errorf("Send = %+v with %d letters", got, len(box.letters))
			}
		})
	}
}

// TestLetterRequest checks the request that the expressions of the Upstream read: that of
// the message, on the Route that the current Revision has for it. Nothing that the message
// has keeps the letter from being made.
func TestLetterRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    v1alpha1.UpstreamProtocol
		m    ingress.Message
		expr string
		want string
	}{
		{"kafka", v1alpha1.UpstreamProtocolKafka, ingress.Message{Topic: "orders.created"}, `request.method + " " + request.scheme + " " + request.host + request.path`, "POST kafka /orders.created"},
		{"a subject with a slash", v1alpha1.UpstreamProtocolNATS, ingress.Message{Topic: "a/b.c%2F"}, `request.path`, "/a%2Fb.c%252F"},
		{"levels of mqtt", v1alpha1.UpstreamProtocolMQTT, ingress.Message{Topic: "a/b c//%2F"}, `request.path`, "/a/b%20c//%252F"},
		{"a topic that no path can have", v1alpha1.UpstreamProtocolMQTT, ingress.Message{Topic: "../a\\b\x01"}, `request.path`, "/../a%5Cb%01"},
		{
			"the headers", v1alpha1.UpstreamProtocolNATS,
			ingress.Message{Topic: "t", Headers: []messaging.Header{{Name: "region", Value: "eu"}, {Name: "Region", Value: "us"}, {Name: "two words", Value: "x"}, {Name: "x", Value: "\x00"}}},
			`request.headers["region"] + " " + string(request.headers.size())`, "eu, us 2",
		},
		{
			"fields of a hop", v1alpha1.UpstreamProtocolKafka,
			ingress.Message{Topic: "t", Value: []byte("v"), Headers: []messaging.Header{
				{Name: "connection", Value: "x"},
				{Name: "HOST", Value: "x"},
				{Name: "content-length", Value: "1"},
				{Name: "Transfer-Encoding", Value: "x"},
				{Name: "forwarded", Value: "x"},
				{Name: "x-forwarded-for", Value: "x"},
				{Name: "X-Forwarded-Else", Value: "x"},
				{Name: "ruralz-topic", Value: "other"},
				{Name: "Ruralz-Message-Null", Value: "true"},
				{Name: "ruralz-client-id", Value: "meter-7"},
				{Name: "a", Value: "1"},
			}},
			`request.headers["ruralz-topic"] + " " + string(request.headers.size())`, "t 2",
		},
		{
			"fields of the Node", v1alpha1.UpstreamProtocolKafka,
			ingress.Message{Topic: "t", Key: []byte("k"), Position: "t/0/1", Time: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
			`request.headers["ruralz-topic"] + " " + request.headers["ruralz-message-key"] + " " + request.headers["ruralz-message-id"] + " " + request.headers["ruralz-message-time"]`,
			"t k t/0/1 2027-01-01T00:00:00Z",
		},
		{"a record without a value", v1alpha1.UpstreamProtocolKafka, ingress.Message{Topic: "t"}, `request.headers["ruralz-message-null"]`, "true"},
		{"the content type", v1alpha1.UpstreamProtocolMQTT, ingress.Message{Topic: "t", ContentType: "text/csv"}, `request.headers["content-type"]`, "text/csv"},
		{"nobody", v1alpha1.UpstreamProtocolKafka, ingress.Message{Topic: "t"}, `string(consumer == null) + string(auth == null) + source.ip + route.name`, "truetrue"},
		{"now", v1alpha1.UpstreamProtocolKafka, ingress.Message{Topic: "t"}, `string(now)`, epoch().Format(time.RFC3339)},
		{"the Region of the Node", v1alpha1.UpstreamProtocolNATS, ingress.Message{Topic: "t"}, `region`, "eu-west-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, box := newKit(t, func(o *kitOptions) { o.region = "eu-west-1" }), &mailbox{}
			k.publish(handlertest.Spec{EventSources: sourceOf(tc.p), Letters: box})
			if got := k.h.Send(t.Context(), letterOf(tc.p, tc.m)); got.Result != ingress.LetterSent {
				t.Fatalf("Send = %+v", got)
			}
			got, err := celtest.Program(t, celtest.At(expr.PlaceMessagingHeaders), tc.expr).EvalString(box.letters[0].Vars)
			if err != nil || got != tc.want {
				t.Errorf("%s = %q, %v; want %q", tc.expr, got, err, tc.want)
			}
		})
	}
}

// TestLetterRequestLimits checks that the expressions read no more than the header block of
// a request may hold, counted as request hardening does: the path, the fields of the Node,
// the content type and the headers of the message, in this order and without what does not
// fit. The letter has everything that the message has.
func TestLetterRequestLimits(t *testing.T) {
	const limit = 1000
	text := func(n int64) string { return strings.Repeat("v", int(n)) }
	// left is what the limit leaves for the headers of a message of the topic t.
	left := limit - targetSize("POST", "kafka", "", len("/t")) - lineSize("ruralz-topic", len("t"))
	// fill has such a value that the line takes n bytes.
	fill := func(name string, n int64) messaging.Header {
		return messaging.Header{Name: name, Value: text(n - lineSize(name, 0))}
	}
	numbered := func(n int) []messaging.Header {
		hs := make([]messaging.Header, n)
		for i := range hs {
			hs[i] = messaging.Header{Name: fmt.Sprintf("h-%d", i)}
		}
		return hs
	}
	for _, tc := range []struct {
		name  string
		limit int64
		m     ingress.Message
		// null is set for a record without a value, which has one field more.
		null bool
		// path and fields are what the request has, the fields by their names in the
		// order of the alphabet.
		path, fields string
		// size and lines are what it counts for, where that is the point.
		size  int64
		lines int
	}{
		{name: "to the byte", limit: limit, m: ingress.Message{Topic: "t", Headers: []messaging.Header{fill("a", 300), fill("b", left-300)}}, path: "/t", fields: "a b ruralz-topic", size: limit},
		{name: "one byte more", limit: limit, m: ingress.Message{Topic: "t", Headers: []messaging.Header{fill("a", 300), fill("b", left-299)}}, path: "/t", fields: "a ruralz-topic"},
		{
			name: "10 MiB more in the middle", limit: limit,
			m:    ingress.Message{Topic: "t", Headers: []messaging.Header{fill("a", 300), fill("b", 10<<20), {Name: text(10 << 20)}, fill("c", left-300)}},
			path: "/t", fields: "a c ruralz-topic", size: limit,
		},
		{name: "256 lines", limit: 64 << 10, m: ingress.Message{Topic: "t", Headers: numbered(MaxFieldLines - 1)}, path: "/t", lines: MaxFieldLines},
		{name: "257 lines", limit: 64 << 10, m: ingress.Message{Topic: "t", Headers: append([]messaging.Header{{Name: "first"}}, numbered(MaxFieldLines-1)...)}, path: "/t", lines: MaxFieldLines},
		{name: "256 lines of one name", limit: 64 << 10, m: ingress.Message{Topic: "t", Headers: slices.Repeat([]messaging.Header{{Name: "a"}}, 4000)}, path: "/t", fields: "a ruralz-topic", lines: MaxFieldLines},
		{name: "a path to the byte", limit: limit, m: ingress.Message{Topic: text(limit - targetSize("POST", "kafka", "", 1))}, path: "/" + text(limit-targetSize("POST", "kafka", "", 1)), size: limit},
		{name: "a path of one byte more", limit: limit, m: ingress.Message{Topic: text(limit - targetSize("POST", "kafka", "", 0)), Headers: []messaging.Header{{Name: "a"}}}, fields: "a"},
		{name: "a path that is too long once it is encoded", limit: limit, m: ingress.Message{Topic: "t" + strings.Repeat(" ", 300) + "t"}, fields: "ruralz-topic"},
		{
			name: "the fields of the Node before those of the message", limit: limit, null: true,
			m: ingress.Message{
				Topic: "t", Key: []byte("k"), Position: "t/0/1", Time: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), ContentType: "text/csv",
				Headers: []messaging.Header{fill("a", left-282), {Name: "b"}},
			},
			path: "/t", fields: "b content-type ruralz-message-id ruralz-message-key ruralz-message-null ruralz-message-time ruralz-topic",
		},
		{
			name: "a key, an ID and a content type that are too long", limit: limit,
			m:    ingress.Message{Topic: "t", Key: []byte(text(10 << 20)), ContentType: text(10 << 20), Headers: []messaging.Header{{Name: "ruralz-message-id", Value: text(10 << 20)}, {Name: "a"}}},
			path: "/t", fields: "a ruralz-topic",
		},
		{name: "a limit below what every request has", limit: 1, m: ingress.Message{Topic: "t", Headers: []messaging.Header{{Name: "a"}}}},
		{name: "the ceiling of the process", limit: 1 << 40, m: ingress.Message{Topic: "t", Headers: []messaging.Header{fill("a", 250<<10), fill("b", 250<<10)}}, path: "/t", fields: "a ruralz-topic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, box := newKit(t), &mailbox{}
			k.publish(handlertest.Spec{
				EventSources: sourceOf(v1alpha1.UpstreamProtocolKafka), Letters: box, Limits: snapshot.Limits{MaxRequestHeaderBytes: tc.limit},
			})
			if !tc.null {
				tc.m.Value = []byte("v")
			}
			whole := tc.m
			if got := k.h.Send(t.Context(), letterOf(v1alpha1.UpstreamProtocolKafka, tc.m)); got.Result != ingress.LetterSent {
				t.Fatalf("Send = %+v", got)
			}
			q := box.letters[0].Vars.Request
			names := make([]string, 0, len(q.Header))
			for name := range q.Header {
				names = append(names, strings.ToLower(name))
			}
			slices.Sort(names)
			if fields := strings.Join(names, " "); q.Path != tc.path || tc.fields != "" && fields != tc.fields {
				t.Errorf("the path has %d bytes, want %d, with the fields %.200q, want %q", len(q.Path), len(tc.path), fields, tc.fields)
			}
			size, lines := requestSize(t, q)
			if most := min(tc.limit, listener.MaxHeaderBytes); size > max(most, targetSize("POST", "kafka", "", 0)) || lines > MaxFieldLines {
				t.Errorf("the request has %d bytes and %d lines, over the %d bytes of a request", size, lines, most)
			}
			if tc.size != 0 && size != tc.size || tc.lines != 0 && lines != tc.lines {
				t.Errorf("the request has %d bytes and %d lines, want %d and %d", size, lines, tc.size, tc.lines)
			}
			got := box.letters[0]
			if m := got.Message; len(m.Headers) != len(whole.Headers) || !reflect.DeepEqual(m.Headers, whole.Headers) || !bytes.Equal(m.Key, whole.Key) || got.ContentType != whole.ContentType {
				t.Errorf("the letter has %d of %d headers, or another key or content type", len(m.Headers), len(whole.Headers))
			}
		})
	}
}

// requestSize returns what request hardening counts for q.
func requestSize(t *testing.T, q *expr.Request) (size int64, lines int) {
	t.Helper()
	u, err := url.Parse(q.Path)
	if err != nil {
		t.Fatal(err)
	}
	return fieldListSize(&http.Request{Method: q.Method, Host: q.Host, URL: u, Header: q.Header}, q.Scheme)
}

// TestLetterExpressionsAreBounded checks that a message cannot have a Node compute more
// than a request can. The expression is cheap for every request, so it runs without a count
// of what it costs, and the same one passes the limit of that count over a message with a
// header of 4 MiB. Of the letter it reads what a request may have.
func TestLetterExpressionsAreBounded(t *testing.T) {
	const src = `"big" in request.headers ? (request.headers["big"].lowerAscii() == "x" ? "x" : "read") : "cut"`
	big := strings.Repeat("v", 4<<20)
	m := ingress.Message{Topic: "t", Headers: []messaging.Header{{Name: "big", Value: big}, {Name: "small", Value: "1"}}}
	program := func(src string, caps expr.InputCaps) expr.Program {
		p, issues := celtest.Compiler(t).NewBuilder(nil, caps).Compile(celtest.At(expr.PlaceRouteMatchWhen), src)
		if p == nil {
			t.Fatalf("compile: %+v", issues)
		}
		return p
	}
	const read = `(` + src + `) == "read"`
	whole := &expr.Vars{Request: &expr.Request{Method: "POST", Scheme: "kafka", Path: "/t", Header: http.Header{"Big": {big}}}, Source: &expr.Source{}, Route: &expr.Route{}}
	var limit *expr.EvalError
	if _, err := program(read, expr.InputCaps{}).EvalBool(whole); !errors.As(err, &limit) || limit.Kind != expr.KindCostLimit {
		t.Fatalf("over the whole message and with a count the expression ends with %v, want the cost limit", err)
	}
	untracked := program(read, celtest.Caps(nil))
	if ok, err := untracked.EvalBool(whole); !ok || err != nil {
		t.Fatalf("over the whole message and without a count the expression gives %v, %v: it has one", ok, err)
	}
	k, box, router := newKit(t), &mailbox{}, &topicRouter{res: snapshot.MatchResult{Route: -1}, when: untracked}
	snap := handlertest.Snapshot(t, handlertest.Spec{EventSources: sourceOf(v1alpha1.UpstreamProtocolKafka), Letters: box})
	snap.Routers["orders"] = router
	if _, err := k.holder.Publish(snap); err != nil {
		t.Fatal(err)
	}
	if got := k.h.Send(t.Context(), letterOf(v1alpha1.UpstreamProtocolKafka, m)); got.Result != ingress.LetterSent {
		t.Fatalf("Send = %+v", got)
	}
	got, err := celtest.Program(t, celtest.At(expr.PlaceMessagingHeaders), src+` + " " + request.headers["small"]`).EvalString(box.letters[0].Vars)
	if err != nil || got != "cut 1" {
		t.Errorf("the expression of the Upstream gives %q, %v", got, err)
	}
	if router.matched {
		t.Error("match.when has read the header that no request can have")
	}
	if size, _ := requestSize(t, box.letters[0].Vars.Request); size > 1000 {
		t.Errorf("the expressions read %d bytes of the message", size)
	}
}

// TestLetterMatchWhen checks that match.when of a Route reads the same request as the
// Upstream, and that a message whose path alone is over the limit has no Route at all, nor
// one whose topic no path can have.
func TestLetterMatchWhen(t *testing.T) {
	x := messaging.Header{Name: "x", Value: "1"}
	for _, tc := range []struct {
		name  string
		m     ingress.Message
		asked bool
		want  string
	}{
		{"behind a header that does not fit", ingress.Message{Topic: "t", Headers: []messaging.Header{{Name: "big", Value: strings.Repeat("v", 10<<20)}, x}}, true, "orders"},
		{"behind as many headers as fit", ingress.Message{Topic: "t", Headers: append(slices.Repeat([]messaging.Header{{Name: "a"}}, MaxFieldLines), x)}, true, ""},
		{"with a path that does not fit", ingress.Message{Topic: strings.Repeat("t", 64<<10), Headers: []messaging.Header{x}}, false, ""},
		{"with a topic that no path can have", ingress.Message{Topic: "..", Headers: []messaging.Header{x}}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, box := newKit(t), &mailbox{}
			router := &topicRouter{res: snapshot.MatchResult{Route: 0}, when: celtest.Program(t, celtest.At(expr.PlaceRouteMatchWhen), `"x" in request.headers && request.headers["x"] == "1"`)}
			snap := handlertest.Snapshot(t, handlertest.Spec{EventSources: sourceOf(v1alpha1.UpstreamProtocolKafka), Letters: box, Routes: []handlertest.Route{route("orders", ok())}})
			snap.Routers["orders"] = router
			if _, err := k.holder.Publish(snap); err != nil {
				t.Fatal(err)
			}
			if got := k.h.Send(t.Context(), letterOf(v1alpha1.UpstreamProtocolKafka, tc.m)); got.Result != ingress.LetterSent {
				t.Fatalf("Send = %+v", got)
			}
			if got := box.letters[0].Vars.Route.Name; got != tc.want || (router.q != nil) != tc.asked {
				t.Errorf("the Route is %q, want %q, and the Router was asked: %v", got, tc.want, router.q != nil)
			}
		})
	}
}

// TestLetterMatchesInARegion checks that match.when of a Route reads the Region of the Node
// for a dead letter, as it does for the message before it: a Node of another Region finds no
// Route for it.
func TestLetterMatchesInARegion(t *testing.T) {
	for region, want := range map[string]string{"eu-west-1": "orders", "us-east-1": "", "": ""} {
		k, box := newKit(t, func(o *kitOptions) { o.region = region }), &mailbox{}
		snap := handlertest.Snapshot(t, handlertest.Spec{EventSources: sourceOf(v1alpha1.UpstreamProtocolKafka), Letters: box, Routes: []handlertest.Route{route("orders", ok())}})
		snap.Routers["orders"] = &topicRouter{res: snapshot.MatchResult{Route: 0}, when: celtest.Program(t, celtest.At(expr.PlaceRouteMatchWhen), `region == "eu-west-1"`)}
		if _, err := k.holder.Publish(snap); err != nil {
			t.Fatal(err)
		}
		if got := k.h.Send(t.Context(), letterOf(v1alpha1.UpstreamProtocolKafka, ingress.Message{Topic: "t"})); got.Result != ingress.LetterSent {
			t.Fatalf("Send = %+v", got)
		}
		if got := box.letters[0].Vars.Route.Name; got != want {
			t.Errorf("on a Node in %q the Route is %q, want %q", region, got, want)
		}
	}
}

// topicRouter is the Router of a source, which has one answer, but for a message that when,
// if there is one, does not match.
type topicRouter struct {
	res     snapshot.MatchResult
	when    expr.Program
	q       *snapshot.MatchRequest
	matched bool
}

func (r *topicRouter) Match(q *snapshot.MatchRequest, _ []expr.Param) snapshot.MatchResult {
	r.q = q
	if r.when == nil {
		return r.res
	}
	var err error
	if r.matched, err = r.when.EvalBool(q.Vars); err != nil || !r.matched {
		return snapshot.MatchResult{Route: -1, Err: err}
	}
	return r.res
}

// TestLetterRoute checks that the expressions of the Upstream read the names of match.topic
// and the Route, where the current Revision has one for the message.
func TestLetterRoute(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  snapshot.MatchResult
		want string
	}{
		{"a Route", snapshot.MatchResult{Route: 0, Params: []expr.Param{{Name: "event", Raw: "created", Value: "created"}}}, "orders created"},
		{"no Route", snapshot.MatchResult{Route: -1}, " "},
		{"a match.when that fails", snapshot.MatchResult{Route: -1, Err: errors.New("no")}, " "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, box, router := newKit(t), &mailbox{}, &topicRouter{res: tc.res}
			snap := handlertest.Snapshot(t, handlertest.Spec{EventSources: sourceOf(v1alpha1.UpstreamProtocolNATS), Letters: box, Routes: []handlertest.Route{route("orders", ok())}})
			snap.Routers["orders"] = router
			if _, err := k.holder.Publish(snap); err != nil {
				t.Fatal(err)
			}
			if got := k.h.Send(t.Context(), letterOf(v1alpha1.UpstreamProtocolNATS, ingress.Message{Topic: "orders.created"})); got.Result != ingress.LetterSent {
				t.Fatalf("Send = %+v", got)
			}
			if q := router.q; q.Path != "/orders.created" || q.Method != http.MethodPost || q.Header["Ruralz-Topic"] == nil || q.Vars == nil {
				t.Errorf("the Router is asked for %+v", q)
			}
			const x = `route.name + " " + (has(request.pathParams.event) ? request.pathParams.event : "")`
			got, err := celtest.Program(t, celtest.At(expr.PlaceMessagingHeaders), x).EvalString(box.letters[0].Vars)
			if err != nil || got != tc.want {
				t.Errorf("%s = %q, %v; want %q", x, got, err, tc.want)
			}
		})
	}
}

// TestLetterCutOff checks that the end of the snapshot ends a letter that is under way, as
// its caller does.
func TestLetterCutOff(t *testing.T) {
	for name, cut := range map[string]func(k *kit, cancel func()){
		"by the caller": func(_ *kit, cancel func()) { cancel() },
		"by the Drain": func(k *kit, _ func()) {
			if _, err := k.holder.EndAll(context.Background(), snapshot.EndDrain); err != nil {
				k.t.Error(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			k, box := newKit(t), &mailbox{err: context.Canceled}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			box.during = func(leg context.Context) {
				cut(k, cancel)
				<-leg.Done()
			}
			snap := k.publish(handlertest.Spec{EventSources: sourceOf(v1alpha1.UpstreamProtocolNATS), Letters: box})
			if got := k.h.Send(ctx, letterOf(v1alpha1.UpstreamProtocolNATS, ingress.Message{})); got.Result != ingress.LetterHeld {
				t.Errorf("Send = %+v, want a letter that is held", got)
			}
			if pins(snap) != 0 {
				t.Error("the snapshot stays pinned")
			}
		})
	}
}

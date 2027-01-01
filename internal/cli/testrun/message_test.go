// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestMessageCaseProblems checks what the members of a message case may hold whatever
// the Bundle has, as TestCaseFileProblems does for the others.
func TestMessageCaseProblems(t *testing.T) {
	const (
		message = "name: c, protocol: message, "
		topic   = message + "request: {topic: a}"
		dead    = topic + ", expect: {result: dead-letter, deadLetter: "
	)
	for _, tc := range []struct{ name, one, want string }{
		{"no topic", "{" + message + "request: ^{json: {}}}", "topic is required"},
		{"method of message", "{" + message + "request: {topic: a, ^method: POST}}", "method is for protocols http and sse, not message"},
		{"qos of message", "{" + message + "request: {topic: a, ^qos: 1}}", "qos is for protocol mqtt, not message"},
		{"tls of message", "{" + topic + ", ^tls: {}}", "tls is for protocols http, sse, grpc, websocket and mqtt, not message"},
		{"steps of message", "{" + topic + ", ^steps: []}", "steps is for protocol websocket, not message"},
		{"unknown member of a request", "{" + message + "request: {topic: a, ^partition: 1}}", `unknown field "partition"`},
		{"empty source", "{" + message + `request: {topic: a, source: ^""}}`, "source must be a non-empty string"},
		{"key of a number", "{" + message + "request: {topic: a, key: ^42}}", "key must be a string"},
		{"empty id", "{" + message + `request: {topic: a, id: ^""}}`, "id must be a non-empty string"},
		{"time of a date", "{" + message + "request: {topic: a, time: ^2027-01-31}}", "time must be a time of RFC 3339, such as 2027-01-31T08:00:00Z"},
		{"time of a number", "{" + message + "request: {topic: a, time: ^1700000000}}", "time must be a time of RFC 3339, such as 2027-01-31T08:00:00Z"},
		{"null false", "{" + message + `request: {topic: a, "null": ^false}}`, "null must be true"},
		{"null and body", "{" + message + `request: ^{topic: a, "null": true, body: ""}}`, "a request holds at most one of body, json and null"},
		{"null and json", "{" + message + `request: ^{topic: a, "null": true, json: 1}}`, "a request holds at most one of body, json and null"},
		{"body and json", "{" + message + "request: ^{topic: a, body: x, json: 1}}", "a request holds at most one of body and json"},
		{"headers of a list", "{" + message + "request: {topic: a, headers: ^[]}}", "headers must be an object"},
		{"header outside", "{" + message + "request: {topic: a, headers: {a: {file: ^../x}}}}", `header "a" file must be a path inside the case file's directory`},

		{"empty expect", "{" + topic + ", expect: ^{}}", "expect must be an object with any of result, status, code, attempts and deadLetter"},
		{"headers of message", "{" + topic + ", expect: {^headers: {a: b}}}", "headers is for protocols http, sse, grpc and websocket, not message"},
		{"closed of message", "{" + topic + ", expect: {^closed: true}}", "closed is for protocol mqtt, not message"},
		{"unknown member of expect", "{" + topic + ", expect: {^topic: a}}", `unknown field "topic"`},
		{"another result", "{" + topic + ", expect: {result: ^back}}", "result must be done, dead-letter, skip or pause"},
		{"result of a boolean", "{" + topic + ", expect: {result: ^true}}", "result must be done, dead-letter, skip or pause"},
		{"status of no answer", "{" + topic + ", expect: {status: ^0}}", "status must be an integer from 100 to 599"},
		{"code of no registry", "{" + topic + ", expect: {code: ^RZ-RT-11}}", `code must be an RZ code, or "" for an answer without one`},
		{"code of a number", "{" + topic + ", expect: {code: ^11}}", "code must be a string"},
		{"attempts below 0", "{" + topic + ", expect: {attempts: ^-1}}", "attempts must be an integer from 0 to 2147483647"},

		{"deadLetter of a message that is done", "{" + topic + ", expect: {deadLetter: ^{topic: a}}}", "deadLetter needs the result dead-letter"},
		{"deadLetter of a message that is skipped", "{" + topic + ", expect: {result: skip, deadLetter: ^{topic: a}}}", "deadLetter needs the result dead-letter"},
		{"deadLetter of a string", "{" + dead + "^a}}", "deadLetter must be an object with any of topic, key, headers, json and bodyContains"},
		{"empty deadLetter", "{" + dead + "^{}}}", "deadLetter must be an object with any of topic, key, headers, json and bodyContains"},
		{"unknown member of deadLetter", "{" + dead + "{^upstream: a}}}", `unknown field "upstream"`},
		{"topic of a dead letter", "{" + dead + `{topic: ^""}}}`, "topic must be a non-empty string"},
		{"key of a dead letter", "{" + dead + "{key: ^1}}}", "key must be a string"},
		{"headers of a dead letter", "{" + dead + "{headers: ^a}}}", "headers must be an object"},
		{"header of a dead letter from a file", "{" + dead + "{headers: {a: ^{file: b}}}}}", `header "a" must be a string`},
		{"bodyContains of a dead letter", "{" + dead + "{bodyContains: ^1}}}", "bodyContains must be a string"},
	} {
		t.Run(tc.name, func(t *testing.T) { checkProblem(t, tc.one, tc.want) })
	}
}

// Event sources of the tests, one of each protocol.
func kafkaSource() eventSource {
	return eventSource{name: "orders", protocol: v1alpha1.UpstreamProtocolKafka, topics: []string{"shop.orders", "shop.refunds"}}
}

func natsSource() eventSource {
	return eventSource{name: "stock", protocol: v1alpha1.UpstreamProtocolNATS, topics: []string{"stock.*", "shelf.>"}}
}

func mqttSource() eventSource {
	return eventSource{name: "sensors", protocol: v1alpha1.UpstreamProtocolMQTT, topics: []string{"sensors/+/temperature", "#"}}
}

// TestMessagesThatNoSourceReads checks what a message case may hold as the event sources of the Bundle
// have it: a problem has its place in the case file, and nothing else is one.
func TestMessagesThatNoSourceReads(t *testing.T) {
	all := []eventSource{kafkaSource(), natsSource(), mqttSource()}
	for _, tc := range []struct {
		name    string
		request string
		sources []eventSource
		want    string
	}{
		{"the only source", "{topic: shop.orders}", []eventSource{kafkaSource()}, ""},
		{"a source by its name", "{source: stock, topic: stock.in}", all, ""},
		{"everything that Kafka has", `{source: orders, topic: shop.refunds, key: "", id: "a\nb", time: 2027-01-31T08:00:00.5+01:00, headers: {"a b": "c\nd", content-type: a, Content-Type: b}, "null": true}`, all, ""},
		{"everything that NATS has", "{source: stock, topic: shelf.a.b, id: a b, time: 2027-01-31T08:00:00Z, headers: {Nats-Rollup: all}, body: x}", all, ""},
		{"everything that MQTT has", "{source: sensors, topic: a/b, id: a, headers: {a b: c, content-type: text/csv}, body: x}", all, ""},

		{"no source at all", "{topic: a}", nil, "protocol message needs an event source, and the Bundle has none"},
		{"no name among several", "^{topic: shop.orders}", all, "source is required: the Bundle has the event sources orders, stock and sensors"},
		{"an unknown source", "{source: ^order, topic: shop.orders}", all, `the Bundle has no event source "order", only orders, stock and sensors`},

		{"a topic that the source does not read", "{source: orders, topic: ^shop.carts}", all, `topic "shop.carts": the event source orders does not read it`},
		{"a subject that the source does not read", "{source: stock, topic: ^stock.a.b}", all, `topic "stock.a.b": the event source stock does not read it`},
		{"a topic that no wildcard takes", "{source: sensors, topic: ^$SYS/uptime}", all, `topic "$SYS/uptime": the event source sensors does not read it`},
		{"a topic of no Kafka", "{source: orders, topic: ^shop/orders}", all, `topic "shop/orders": a topic of Kafka holds only ASCII letters, digits, ., _ and -`},
		{"a subject of several", `{source: stock, topic: ^"stock.*"}`, all, `topic "stock.*": a message goes to one subject of NATS, so * and > are not in it`},
		{"a filter of MQTT", `{source: sensors, topic: ^"#"}`, all, `topic "#": a message goes to one topic of MQTT, so + and # are not in it`},

		{"a key for NATS", "{source: stock, topic: stock.in, key: ^a}", all, "key is for event sources of kafka, and stock is one of nats"},
		{"a key for MQTT", "{source: sensors, topic: a, key: ^a}", all, "key is for event sources of kafka, and sensors is one of mqtt"},
		{"null for NATS", `{source: stock, topic: stock.in, "null": ^true}`, all, "null is for event sources of kafka, and stock is one of nats"},
		{"a time for MQTT", "{source: sensors, topic: a, time: ^2027-01-31T08:00:00Z}", all, "time is for event sources of kafka and nats, and sensors is one of mqtt"},

		{"a header name of no NATS", `{source: stock, topic: stock.in, headers: {^"a b": c}}`, all, `the name of header "a b": the name of a header of NATS holds visible ASCII characters without a colon`},
		{"a header of no NATS", `{source: stock, topic: stock.in, headers: {a: ^"b\nc"}}`, all, `header "a": the value of a header of NATS has no line break`},
		{"a header of no MQTT", `{source: sensors, topic: a, headers: {a: ^"b\tc"}}`, all, `header "a": a text of MQTT is UTF-8 without control characters and noncharacters`},
		{"two content types for MQTT", "{source: sensors, topic: a, headers: {content-type: a, ^Content-type: b}}", all, `header "Content-type": a message has one Content Type`},
		{"an id of no NATS", `{source: stock, topic: stock.in, id: ^"a\nb"}`, all, "id: the value of a header of NATS has no line break"},
		{"an id of no MQTT", `{source: sensors, topic: a, id: ^"a\tb"}`, all, "id: a text of MQTT is UTF-8 without control characters and noncharacters"},
		{"two ids for Kafka", "{source: orders, topic: shop.orders, id: a, headers: {^Ruralz-Message-Id: b}}", all, `header "Ruralz-Message-Id" is set by id`},
		{"two ids for NATS", "{source: stock, topic: stock.in, id: a, headers: {^nats-msg-id: b}}", all, `header "nats-msg-id" is set by id`},
		{"an id as a header", "{source: orders, topic: shop.orders, headers: {ruralz-message-id: b}}", all, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			one := "{name: c, protocol: message, request: " + tc.request + "}"
			if !strings.Contains(one, "^") {
				// Without an event source the protocol is the problem.
				one = strings.Replace(one, "message", "^message", 1)
			}
			content, at := marked(filepath.Join(dir, "cases.yaml"), one)
			var stderr bytes.Buffer
			_ = address(load(t, dir, content), tc.sources).exit(command.NewIO(&stderr, &stderr, nil, epoch, "linux"))
			want := ""
			if tc.want != "" {
				want = at + tc.want + "\n"
			}
			if got := stderr.String(); got != want {
				t.Errorf("problems\n%swant\n%s", got, want)
			}
		})
	}
}

// TestEventSourcesOfABundle checks that the event sources of a Bundle have the protocol of their Upstream.
func TestEventSourcesOfABundle(t *testing.T) {
	broker := func(name string, p v1alpha1.UpstreamProtocol) *hub.Resource {
		return &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindUpstream, Name: name}, Object: &v1alpha1.Upstream{Spec: v1alpha1.UpstreamSpec{Protocol: p}}}
	}
	gateway := func(sources ...v1alpha1.EventSource) *hub.Resource {
		return &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindGateway, Name: "edge"}, Object: &v1alpha1.Gateway{Spec: v1alpha1.GatewaySpec{EventSources: sources}}}
	}
	b := hub.NewBundle([]*hub.Resource{
		gateway(
			v1alpha1.EventSource{Name: "orders", Upstream: "stream", Topics: []string{"shop.orders", "shop.refunds"}},
			v1alpha1.EventSource{Name: "sensors", Upstream: "devices", Topics: []string{"#"}},
		),
		broker("stream", v1alpha1.UpstreamProtocolKafka), broker("devices", v1alpha1.UpstreamProtocolMQTT),
	})
	want := []eventSource{kafkaSource(), {name: "sensors", protocol: v1alpha1.UpstreamProtocolMQTT, topics: []string{"#"}}}
	got := eventSources(b)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("eventSources = %+v, want %+v", got, want)
	}
	if names := sourceNames(got); names != "orders and sensors" {
		t.Errorf("sourceNames = %q", names)
	}
	if got := eventSources(hub.NewBundle([]*hub.Resource{gateway()})); len(got) != 0 {
		t.Errorf("a Gateway without event sources has %+v", got)
	}
}

// messageCase returns a message case with the members request, in braces, and expect; an empty one is none.
func messageCase(request, expect string) string {
	one := "{name: c, protocol: message, request: " + request
	if expect != "" {
		one += ", expect: " + expect
	}
	return caseFileOf(one + "}")
}

// messageFailures runs the one case of content, in dir, whose message goes to source, and returns
// its failures. take is the event source.
func messageFailures(t *testing.T, clk *clocktest.Fake, dir, content string, source eventSource, take deliverer) []string {
	t.Helper()
	files := load(t, dir, content)
	if probs := address(files, []eventSource{source}); len(probs) > 0 {
		t.Fatalf("problems: %q", probs)
	}
	tg := newTarget(addresses{}, clk, nil)
	tg.deliver = take
	return tg.runCase(t.Context(), files[0].cases[0])
}

// wireHeader returns a header of a message on the wire.
func wireHeader(name, value string) adminapi.TestHeader {
	return adminapi.TestHeader{Name: name, Value: []byte(value)}
}

// TestWhatAMessageCaseSends checks the message that a source gets of a case, for each protocol.
func TestWhatAMessageCaseSends(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "trace", "\xff\x00\n")
	given := time.Date(2027, 1, 31, 7, 0, 0, 500_000_000, time.UTC)
	for _, tc := range []struct {
		name    string
		source  eventSource
		request string
		want    adminapi.TestMessage
	}{
		{"nothing said, to Kafka", kafkaSource(), "{topic: shop.orders}", adminapi.TestMessage{Source: "orders", Topic: "shop.orders", Value: []byte{}, Time: epoch()}},
		{
			"everything, to Kafka", kafkaSource(),
			`{source: orders, topic: shop.orders, key: "42", id: 0f8e7c, time: 2027-01-31T08:00:00.5+01:00, headers: {trace: {file: trace}, Trace: b}, json: {total: 1.50}}`,
			adminapi.TestMessage{
				Source: "orders", Topic: "shop.orders", Key: []byte("42"), Value: []byte(`{"total":1.50}`), Time: given,
				Headers: []adminapi.TestHeader{wireHeader("trace", "\xff\x00"), wireHeader("Trace", "b"), wireHeader("content-type", "application/json"), wireHeader("ruralz-message-id", "0f8e7c")},
			},
		},
		{"an empty key and no value, to Kafka", kafkaSource(), `{topic: shop.orders, key: "", "null": true}`, adminapi.TestMessage{Source: "orders", Topic: "shop.orders", Key: []byte{}, Time: epoch()}},
		{"an empty body, to Kafka", kafkaSource(), `{topic: shop.orders, body: ""}`, adminapi.TestMessage{Source: "orders", Topic: "shop.orders", Value: []byte{}, Time: epoch()}},
		{
			"json with a content type of its own, to NATS", natsSource(), "{topic: stock.in, id: a, headers: {Content-Type: application/cloudevents+json}, json: {}}",
			adminapi.TestMessage{
				Source: "stock", Topic: "stock.in", Value: []byte("{}"), Time: epoch(),
				Headers: []adminapi.TestHeader{wireHeader("Content-Type", "application/cloudevents+json"), wireHeader("Nats-Msg-Id", "a")},
			},
		},
		{
			"json, to MQTT", mqttSource(), "{topic: sensors/a/temperature, id: a, headers: {unit: celsius}, json: 21.5}",
			adminapi.TestMessage{
				Source: "sensors", Topic: "sensors/a/temperature", Value: []byte("21.5"), ContentType: "application/json",
				Headers: []adminapi.TestHeader{wireHeader("unit", "celsius"), wireHeader("ruralz-message-id", "a")},
			},
		},
		{
			"a body with a content type, to MQTT", mqttSource(), "{topic: a, headers: {Content-Type: text/csv}, body: 'a,b'}",
			adminapi.TestMessage{Source: "sensors", Topic: "a", Value: []byte("a,b"), ContentType: "text/csv"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got adminapi.TestMessage
			check(t, messageFailures(t, clocktest.New(epoch()), dir, messageCase(tc.request, ""), tc.source, func(_ context.Context, m *adminapi.TestMessage, tell func(adminapi.TestOutcome)) error {
				got = *m
				tell(adminapi.TestOutcome{Attempts: 1, Status: 200, Result: adminapi.TestDone})
				return nil
			}))
			if !got.Time.Equal(tc.want.Time) {
				t.Errorf("the time is %v, want %v", got.Time, tc.want.Time)
			}
			got.Time = tc.want.Time
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("the source gets\n%+v\nwant\n%+v", got, tc.want)
			}
		})
	}
}

// TestRepeatedMessages: a message without a time has that of each run.
func TestRepeatedMessages(t *testing.T) {
	clk := clocktest.New(epoch())
	var times []time.Time
	check(t, messageFailures(t, clk, t.TempDir(), caseFileOf("{name: c, protocol: message, repeat: 2, request: {topic: shop.orders}}"), kafkaSource(),
		func(_ context.Context, m *adminapi.TestMessage, tell func(adminapi.TestOutcome)) error {
			times = append(times, m.Time)
			clk.Advance(time.Second)
			tell(adminapi.TestOutcome{Attempts: 1, Status: 200, Result: adminapi.TestDone})
			return nil
		}))
	if want := []time.Time{epoch(), epoch().Add(time.Second)}; !reflect.DeepEqual(times, want) {
		t.Errorf("the times are %v, want %v", times, want)
	}
}

// TestOutcomes checks what becomes of a message against what its case expects: every part that differs is a
// failure, and another result alone says how the last attempt ended.
func TestOutcomes(t *testing.T) {
	letter := &adminapi.TestLetter{
		Upstream: "stream", Topic: "shop.orders.dead", Key: []byte("42"), Value: []byte(`{"total":10}`),
		Headers: []adminapi.TestHeader{wireHeader("ruralz-dead-letter-source", "orders"), wireHeader("X-Tag", "a"), wireHeader("x-tag", "b")},
	}
	dead := adminapi.TestOutcome{Attempts: 1, Status: 400, Code: "RZ-RT-011", Result: adminapi.TestDeadLetter, DeadLetter: letter}
	done := adminapi.TestOutcome{Attempts: 2, Status: 200, Result: adminapi.TestDone}
	keyless := dead
	keyless.DeadLetter = &adminapi.TestLetter{Upstream: "stream", Topic: "t", Value: []byte("text")}
	for _, tc := range []struct {
		name, expect string
		outcome      adminapi.TestOutcome
		want         []string
	}{
		{"done", "", done, nil},
		{"done, said", `{result: done, status: 200, code: "", attempts: 2}`, done, nil},
		{"a dead letter", "{result: dead-letter, status: 400, code: RZ-RT-011, attempts: 1, deadLetter: {topic: shop.orders.dead, key: '42', headers: {ruralz-dead-letter-source: orders, x-tag: 'a, b'}, json: {total: 10.0}, bodyContains: total}}", dead, nil},
		{"a dead letter of which nothing is said", "{result: dead-letter}", dead, nil},
		{"skipped", "{result: skip, attempts: 0}", adminapi.TestOutcome{Status: 431, Code: "RZ-RT-002", Result: adminapi.TestSkip}, nil},
		{"a pause", "{result: pause, status: 404}", adminapi.TestOutcome{Attempts: 1, Status: 404, Result: adminapi.TestPause}, nil},

		{"another result", "", dead, []string{"result dead-letter with status 400 and code RZ-RT-011 after 1 attempt, want done"}},
		{"another result without a code", "{result: skip, status: 200}", adminapi.TestOutcome{Attempts: 5, Status: 503, Result: adminapi.TestPause}, []string{"result pause with status 503 after 5 attempts, want skip"}},
		{
			"a dead letter that cannot be made", "{result: dead-letter}",
			adminapi.TestOutcome{Attempts: 1, Status: 400, Result: adminapi.TestPause, LetterCode: "RZ-RT-015", LetterDetail: "messaging.topicExpression: the topic is empty"},
			[]string{"result pause with status 400 after 1 attempt, want dead-letter", "the dead letter failed with code RZ-RT-015: messaging.topicExpression: the topic is empty"},
		},
		{"another result of a message that no attempt answered", "{result: skip}", adminapi.TestOutcome{Attempts: 1, Result: adminapi.TestPause}, []string{"result pause without an answer after 1 attempt, want skip"}},
		{"another status, code and count", "{status: 201, code: RZ-RT-011, attempts: 1}", done, []string{"status 200, want 201", "code none, want RZ-RT-011", "attempts 2, want 1"}},
		{"a code that was to be none", `{result: dead-letter, code: ""}`, dead, []string{"code RZ-RT-011, want none"}},
		{
			"another dead letter", "{result: dead-letter, deadLetter: {topic: dead, key: '7', headers: {x-tag: a, x-other: b}, json: {total: 11, id: '1'}, bodyContains: nowhere}}", dead,
			[]string{
				`deadLetter topic is "shop.orders.dead", want "dead"`, `deadLetter key is "42", want "7"`, `deadLetter header x-tag is "a, b", want "a"`,
				`deadLetter header x-other missing, want "b"`, "deadLetter.json.id missing", "deadLetter.json.total is 10, want 11", `deadLetter body does not contain "nowhere"`,
			},
		},
		{"a dead letter without a key that is no JSON", "{result: dead-letter, deadLetter: {key: '', json: {}}}", keyless, []string{`deadLetter key missing, want ""`, "deadLetter body is not one JSON value"}},
		{"no dead letter", "{result: dead-letter, deadLetter: {topic: a}}", adminapi.TestOutcome{Attempts: 1, Status: 400, Result: adminapi.TestDeadLetter}, []string{"deadLetter missing"}},
		{"a message that came back", "", adminapi.TestOutcome{Attempts: 1, Status: 503, Result: adminapi.TestBack}, []string{"no result: the event source gave the message back after 1 attempt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := messageFailures(t, clocktest.New(epoch()), t.TempDir(), messageCase("{topic: shop.orders}", tc.expect), kafkaSource(),
				func(_ context.Context, _ *adminapi.TestMessage, tell func(adminapi.TestOutcome)) error {
					// What the message waited for on the way is no result.
					tell(adminapi.TestOutcome{Attempts: 1, Status: 503, Code: "RZ-UP-004"})
					tell(tc.outcome)
					return nil
				})
			check(t, got, tc.want...)
		})
	}
}

// TestMessagesRunOutOfTime: a message that has no end within 30 s fails its case, which says how many attempts
// there were and what the message, or its dead letter, waited for. An end that comes with the time is none.
func TestMessagesRunOutOfTime(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []adminapi.TestOutcome
		want  []string
	}{
		{"the first attempt", nil, []string{"no result within 30s: the first attempt has not ended"}},
		{"the next attempt", []adminapi.TestOutcome{{Attempts: 1, Status: 500}, {Attempts: 2, Status: 503, Code: "RZ-UP-004"}}, []string{"no result within 30s after 2 attempts, the last with status 503 and code RZ-UP-004"}},
		{"room", []adminapi.TestOutcome{{Status: 429, Code: "RZ-RL-002", Held: true}}, []string{"no result within 30s: the message is held back after 0 attempts with status 429 and code RZ-RL-002"}},
		{"room, behind an attempt", []adminapi.TestOutcome{{Attempts: 1, Status: 500}, {Attempts: 1, Code: "RZ-RT-004", Held: true}}, []string{"no result within 30s: the message is held back after 1 attempt with code RZ-RT-004"}},
		{
			"room for its dead letter",
			[]adminapi.TestOutcome{{Attempts: 1, Status: 400, Held: true, LetterCode: "RZ-RT-004"}},
			[]string{"no result within 30s: the message is held back after 1 attempt with status 400", "the dead letter failed with code RZ-RT-004"},
		},
		{"an end that is too late", []adminapi.TestOutcome{{Attempts: 1, Status: 200, Result: adminapi.TestDone}}, []string{"no result within 30s after 1 attempt, the last with status 200"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clocktest.New(epoch())
			got := messageFailures(t, clk, t.TempDir(), messageCase("{topic: shop.orders}", ""), kafkaSource(),
				func(ctx context.Context, _ *adminapi.TestMessage, tell func(adminapi.TestOutcome)) error {
					for _, l := range tc.lines {
						tell(l)
					}
					clk.Advance(RequestTimeout)
					if n := len(tc.lines); n > 0 && tc.lines[n-1].Result != "" {
						return nil
					}
					return ctx.Err()
				})
			check(t, got, tc.want...)
		})
	}
}

// TestMessagesThatNobodyTakes: an error of the call fails the case with its text.
func TestMessagesThatNobodyTakes(t *testing.T) {
	got := messageFailures(t, clocktest.New(epoch()), t.TempDir(), messageCase("{topic: shop.orders}", ""), kafkaSource(),
		func(context.Context, *adminapi.TestMessage, func(adminapi.TestOutcome)) error {
			return errors.New("ruralzd has exited")
		})
	check(t, got, "no result: ruralzd has exited")
}

// TestValuesThatNoBrokerHas: a header from a file is checked once it is read.
func TestValuesThatNoBrokerHas(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "lines", "a\nb")
	got := messageFailures(t, clocktest.New(epoch()), dir, messageCase("{topic: stock.in, headers: {token: {file: lines}}}", ""), natsSource(), nil)
	check(t, got, "header token: the value of a header of NATS has no line break")
}

// TestSecretsOfADeadLetter: a value that the case reads from a file shows in no failure, wherever the dead
// letter has it.
func TestSecretsOfADeadLetter(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "key", "s3cr3t\n")
	letter := &adminapi.TestLetter{
		Topic: "dead.s3cr3t", Key: []byte("s3cr3t"), Value: []byte(`{"token":"Bearer s3cr3t"}`), Headers: []adminapi.TestHeader{wireHeader("token", "s3cr3t")},
	}
	got := messageFailures(t, clocktest.New(epoch()), dir,
		messageCase("{topic: shop.orders, headers: {token: {file: ./key}}}", "{result: dead-letter, deadLetter: {topic: a, key: b, headers: {token: c}, json: {token: d}}}"), kafkaSource(),
		func(_ context.Context, _ *adminapi.TestMessage, tell func(adminapi.TestOutcome)) error {
			tell(adminapi.TestOutcome{Attempts: 1, Status: 400, Result: adminapi.TestDeadLetter, DeadLetter: letter})
			return nil
		})
	check(t, got, `deadLetter topic is "dead.{file: ./key}", want "a"`, `deadLetter key is "{file: ./key}", want "b"`,
		`deadLetter header token is "{file: ./key}", want "c"`, `deadLetter.json.token is "Bearer {file: ./key}", want "d"`)
}

// TestMessageCaseMembers checks what the members of a message case hold once read.
func TestMessageCaseMembers(t *testing.T) {
	c := load(t, t.TempDir(), messageCase(`{source: orders, topic: shop.orders, key: "42", id: a, time: 2027-01-31T08:00:00Z, "null": true}`,
		"{result: dead-letter, status: 400, code: RZ-RT-011, attempts: 3, deadLetter: {topic: t, key: k, headers: {a b: c}, json: {n: 1.50}, bodyContains: x}}"))[0].cases[0]
	r := c.req.message
	if r.node == nil || r.source != "orders" || *r.key != "42" || *r.id != "a" || !r.null || !r.time.Equal(time.Date(2027, 1, 31, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("request = %+v", r)
	}
	three := 3
	want := expect{status: 400, message: messageExpect{
		result: adminapi.TestDeadLetter, code: new("RZ-RT-011"), attempts: &three,
		letter: &letterExpect{topic: new("t"), key: new("k"), headers: []header{{name: "a b", value: "c"}}, json: map[string]any{"n": json.Number("1.50")}, hasJSON: true, bodyContains: new("x")},
	}}
	if !reflect.DeepEqual(c.exp, want) {
		t.Errorf("expect = %+v, want %+v", c.exp, want)
	}
}

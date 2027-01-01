// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Messages whose topic, key, headers and ID come from the body of the request, as a Node
// serves them (docs/architecture/07-multi-protocol.md "Publishing from HTTP").

// byOrder are the messaging settings of a Kafka Upstream whose key is a member of the body.
const byOrder = ordersTopic + "    key: string(request.body.orderId)\n"

// TestPublishedByTheBody covers each field of messaging that reads request.body, with the
// protocols that have it.
func TestPublishedByTheBody(t *testing.T) {
	const order = `{"orderId":"o-7","region":"eu","total":12.5}`
	const ownID = "00000000000000000000000000000001-0000000000000001"
	for _, tt := range []struct {
		protocol, settings, want string
	}{
		{"kafka", byOrder, "orders o-7 " + order + " " + ownID},
		{"kafka", "    topicExpression: '\"orders.\" + string(request.body.region)'\n", "orders.eu  " + order + " " + ownID},
		{"nats", ordersTopic + "    messageId: string(request.body.orderId)\n", "orders  " + order + " o-7"},
		{"mqtt", ordersTopic + "    headers: {total: string(request.body.total)}\n", "orders  " + order + " " + ownID + " total:12.5"},
	} {
		n, b := newPublishing(t, nil)
		n.apply(nil, edge(""), brokerUpstream(tt.protocol, tt.settings, ""), brokerRoute(""))
		rested := n.resting()
		if res := n.ask("/orders/7", order); res.Code != http.StatusAccepted || res.Body.Len() != 0 {
			t.Fatalf("answered %d %s, want 202 without content", res.Code, res.Body)
		}
		if got, want := messageText(t, b), tt.want+" traceparent:"+firstTrace; got != want {
			t.Errorf("%s with\n%sgets\n\t%s\nwant\n\t%s", tt.protocol, tt.settings, got, want)
		}
		rested()
	}
}

// TestPublishedBodyIsStrict covers the body of a client on a Route whose Upstream reads it: one
// that says it is JSON and is none that every reader takes for the same is 400 RZ-RT-028
// before any Policy reads it. One without a JSON media type is null, over which the key
// fails, and so does one that a Policy of the Upstream made JSON that it is not. A Route
// whose Upstream reads no body sends on what came.
func TestPublishedBodyIsStrict(t *testing.T) {
	const twice = `{"orderId":"a","orderId":"b"}`
	const fails = "messaging.key: the expression fails for this request"
	claims := policy("claims", v1alpha1.PolicyTypeHeaders, `{"request":{"set":[{"name":"Content-Type","value":"application/json"}]}}`, "")
	for _, tt := range []struct {
		name, settings, upstream string
		body                     string
		fields                   []string
		status                   int
		code, detail             string
	}{
		{"a name twice", byOrder, "", twice, []string{"Content-Type", "application/json"}, 400, "RZ-RT-028", ""},
		{"half a body", byOrder, "", `{"orderId":`, []string{"Content-Type", "application/json"}, 400, "RZ-RT-028", ""},
		{"JSON in a content coding", byOrder, "", `{"orderId":"a"}`, []string{"Content-Type", "application/json", "Content-Encoding", "gzip"}, 400, "RZ-RT-028", ""},
		{"JSON among other media types", byOrder, "", `{"orderId":"a"}`, []string{"Content-Type", "text/plain, application/json"}, 400, "RZ-RT-028", ""},
		{"text", byOrder, "", twice, []string{"Content-Type", "text/plain"}, 502, "RZ-RT-015", fails},
		{"no content", byOrder, "", "", []string{"Content-Type", "application/json"}, 502, "RZ-RT-015", fails},
		{"a number without string", ordersTopic + "    key: request.body.orderId\n", "", `{"orderId":7}`, []string{"Content-Type", "application/json"}, 502, "RZ-RT-015", fails},
		{"text that a Policy calls JSON", byOrder, attached("claims"), twice, []string{"Content-Type", "text/plain"}, 502, "RZ-RT-015", fails},
		{"a name twice that nobody reads", ordersTopic, "", twice, []string{"Content-Type", "application/json"}, 202, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			seen := &notes{}
			n, b := newPublishing(t, plugins{"client": seen.noting("client")}.as())
			n.apply(nil, edge(""), brokerUpstream("kafka", tt.settings, tt.upstream), brokerRoute(attached("client")), claims, pluginPolicy("client", "onRequestBody", ""))
			defer n.resting()()
			res := n.do(n.request(http.MethodPost, "/orders/7", tt.body, tt.fields...))
			if tt.code == "" {
				if ms := b.Received(); res.Code != tt.status || len(ms) != 1 || string(ms[0].Value) != tt.body {
					t.Errorf("answered %d %s with the messages %+v, want the body as it came", res.Code, res.Body, ms)
				}
				return
			}
			if doc := wantProblem(t, res, tt.status, tt.code); tt.detail != "" && doc.Detail != tt.detail {
				t.Errorf("the detail is %q, want %q", doc.Detail, tt.detail)
			}
			if ms := b.Received(); len(ms) != 0 {
				t.Errorf("the broker got %+v", ms)
			}
			if tt.status == http.StatusBadRequest {
				seen.want(t, "of a body that is refused")
			}
		})
	}
}

// TestPublishedBodyOfPolicies covers the body that the expressions read after Policies have
// rewritten it: that of the Upstream is the last one, and what it writes for a further attempt
// changes neither the subject nor the ID of the message.
func TestPublishedBodyOfPolicies(t *testing.T) {
	route := policy("route", v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"body","name":"orderId","valueExpression":"\"r-\" + string(request.body.orderId)"}]}`, "")
	leg := policy("leg", v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"body","name":"orderId","valueExpression":"\"u-\" + string(request.body.orderId)"}]}`, "")
	n, b := newPublishing(t, nil)
	n.apply(nil, edge(""), brokerUpstream("nats", "    topicExpression: '\"orders.\" + string(request.body.orderId)'\n    messageId: string(request.body.orderId)\n", "  retries: {attempts: 1}\n"+attached("leg")),
		brokerRoute(attached("route")), route, leg)
	defer n.resting()()
	defer n.clk.Advance(refusalsLogged)
	b.Answer(func(*messaging.Message) error {
		if len(b.Received()) == 1 {
			return messaging.Refused(messaging.ReasonBusy, nil)
		}
		return nil
	})
	if res := n.ask("/orders/7", `{"orderId":"7"}`); res.Code != http.StatusAccepted {
		t.Fatalf("answered %d %s, want 202", res.Code, res.Body)
	}
	ms := b.Received()
	if len(ms) != 2 {
		t.Fatalf("the broker got %+v, want two attempts", ms)
	}
	for _, m := range ms {
		if got, want := m.Topic+" "+m.ID+" "+string(m.Value), `orders.u-r-7 u-r-7 {"orderId":"u-r-7"}`; got != want {
			t.Errorf("the broker got %s, want %s", got, want)
		}
	}
}

// TestMessagePublishedByItsBody covers a message of an event source that a Route publishes
// again: its value is the body that the expressions of the Upstream read, as of any request. One
// that is not strict JSON, or whose key fails, is poison.
func TestMessagePublishedByItsBody(t *testing.T) {
	for _, tt := range []struct {
		name  string
		a     *ingress.Arrival
		key   string
		want  ingress.Ending
		means ingress.Result
	}{
		{"JSON", kafkaMessage(`{"orderId":"o-7"}`, "content-type", "application/json"), "o-7", ingress.Ending{Status: 202, Reached: true}, ingress.Succeeded},
		{"a name twice", kafkaMessage(`{"orderId":"a","orderId":"b"}`, "content-type", "application/json"), "", ingress.Ending{Status: 400, Code: "RZ-RT-028"}, ingress.Poison},
		{"no content type", kafkaMessage(`{"orderId":"o-7"}`), "", ingress.Ending{Status: 502, Code: "RZ-RT-015"}, ingress.Poison},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, b := newIngress(t, nil, func(sent) reply { return reply{err: noConnection()} })
			n.apply(nil, ingressEdge("", kafkaSource), brokerUpstream("kafka", byOrder, ""),
				resource("Route", "created", "  match: {topic: orders.created}\n  eventSources: ["+kafkaSource+"]\n  upstreams: [{name: events}]\n"))
			defer n.resting()()
			wantEnding(t, n.arrives(tt.a), tt.want, tt.means)
			if ms := b.Received(); tt.key != "" && (len(ms) != 1 || string(ms[0].Key) != tt.key) || tt.key == "" && len(ms) != 0 {
				t.Errorf("the broker got %+v, want the key %q", ms, tt.key)
			}
		})
	}
}

// TestServedLettersByTheirBody covers the key of a dead letter that comes from its value, and
// is none where the value is the reason why the message is poison.
func TestServedLettersByTheirBody(t *testing.T) {
	const kafka = v1alpha1.UpstreamProtocolKafka
	n, b := newPublishing(t, nil)
	n.apply(nil, edge(poisoned(kafka)+"  limits: {maxRequestBodyBytes: 64Ki}\n"), read(kafka), resource("Upstream", "web", "  protocol: http\n  endpoints:\n    - address: \"web.example:80\"\n"),
		brokerUpstream("kafka", "    topic: rejected\n    key: 'request.body == null ? \"\" : string(request.body.orderId)'\n", ""), ofTopic("created", "orders.{event}", ""))
	defer n.resting()()
	for _, tt := range []struct{ name, value, key string }{
		{"JSON", `{"orderId":"o-7"}`, "o-7"},
		{"a name twice", `{"orderId":"a","orderId":"b"}`, ""},
		{"a value over limits.maxRequestBodyBytes", `{"orderId":"` + strings.Repeat("o", 64<<10) + `"}`, ""},
	} {
		got := n.h.Send(t.Context(), &ingress.Letter{
			Arrival: &ingress.Arrival{
				Message:  &ingress.Message{Topic: "orders.created", Value: []byte(tt.value), Key: []byte("as it came"), Position: "orders.created/0/5", Headers: []messaging.Header{{Name: "content-type", Value: "application/json"}}},
				Listener: "orders", Scheme: string(kafka), Attempt: 1, Fits: func(s *snapshot.Snapshot) bool { return s.EventSources["orders"] != nil },
			},
			Ending: ingress.Ending{Status: http.StatusBadRequest, Code: "RZ-RT-028"}, Hold: func() func() { return func() {} },
		})
		if got != (ingress.LetterEnding{Result: ingress.LetterSent}) {
			t.Errorf("%s: Send = %+v", tt.name, got)
			continue
		}
		if ms := b.Received(); string(ms[len(ms)-1].Key) != tt.key || string(ms[len(ms)-1].Value) != tt.value {
			t.Errorf("%s: the broker got the key %q, want %q and the value as it came", tt.name, ms[len(ms)-1].Key, tt.key)
		}
	}
}

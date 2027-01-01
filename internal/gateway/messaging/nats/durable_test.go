// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// create makes the durable consumer as its operator does, with config in JSON.
func (o *orders) create(config string) {
	o.t.Helper()
	config = `{"durable_name":"billing",` + strings.TrimPrefix(config, "{")
	m, err := o.nc.Request("$JS.API.CONSUMER.DURABLE.CREATE.ORDERS.billing", []byte(`{"stream_name":"ORDERS","config":`+config+`}`), wiretest.Patience)
	if err != nil {
		o.t.Fatal(err)
	}
	var a says
	if err := json.Unmarshal(m.Data, &a); err != nil || a.Error != nil {
		o.t.Fatalf("the server says %s, %v", m.Data, err)
	}
}

// config returns the durable consumer as the server has it, in JSON.
func (o *orders) config() string {
	o.t.Helper()
	m, err := o.nc.Request("$JS.API.CONSUMER.INFO.ORDERS.billing", nil, wiretest.Patience)
	if err != nil {
		o.t.Fatal(err)
	}
	var a struct{ Config json.RawMessage }
	if err := json.Unmarshal(m.Data, &a); err != nil {
		o.t.Fatal(err)
	}
	return string(a.Config)
}

func (o *orders) delete() {
	o.t.Helper()
	if err := o.js.DeleteConsumer(o.t.Context(), "ORDERS", "billing"); err != nil {
		o.t.Fatal(err)
	}
}

func (o *orders) send(values ...string) {
	o.t.Helper()
	for _, v := range values {
		o.publish(&ingress.Message{Topic: "orders.created", Value: []byte(v)})
	}
}

// A Node creates the durable consumer that the stream does not have, with what
// every Node of the source needs.
func TestTheNodeCreatesItsConsumer(t *testing.T) {
	for name, tc := range map[string]struct {
		topics  []string
		start   v1alpha1.EventStart
		want    jetstream.DeliverPolicy
		subject string
		several []string
	}{
		"one subject from the earliest message": {
			topics: []string{"orders.>"}, start: v1alpha1.EventStartEarliest, want: jetstream.DeliverAllPolicy, subject: "orders.>",
		},
		"one subject from the latest message": {
			topics: []string{"orders.*"}, start: v1alpha1.EventStartLatest, want: jetstream.DeliverNewPolicy, subject: "orders.*",
		},
		"several subjects": {
			topics: []string{"orders.paid", "orders.created"}, start: v1alpha1.EventStartEarliest, want: jetstream.DeliverAllPolicy,
			several: []string{"orders.created", "orders.paid"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := newOrders(t)
				b := o.bench()
				b.Subscription.Topics, b.Subscription.Start = tc.topics, tc.start
				r := ingresstest.Read(t, b)
				r.Connected(t)
				c := o.info().Config
				if c.Name != "billing" || c.Durable != "billing" || c.DeliverPolicy != tc.want || c.FilterSubject != tc.subject || !slices.Equal(c.FilterSubjects, tc.several) {
					t.Errorf("the consumer is %+v", c)
				}
				if c.AckPolicy != jetstream.AckExplicitPolicy || c.AckWait != 30*time.Second || c.MaxDeliver != -1 || c.ReplayPolicy != jetstream.ReplayInstantPolicy {
					t.Errorf("the consumer confirms as %+v", c)
				}
				if c.MaxAckPending != -1 || c.MaxWaiting != 16<<10 || c.InactiveThreshold != 0 {
					t.Errorf("the consumer holds the Nodes back with %+v", c)
				}
				o.send("1")
				r.Next(t).End(true)
			})
		})
	}
}

// Nodes that begin at once all use the consumer that one of them creates.
func TestNodesCreateTheConsumerAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOrders(t)
		b := o.bench()
		nodes := make([]*ingresstest.Reader, 8)
		for i := range nodes {
			nodes[i] = ingresstest.Read(t, b)
		}
		for _, r := range nodes {
			r.Connected(t)
			for _, s := range r.States() {
				if s.Err != nil {
					t.Errorf("a Node said %v", s.Err)
				}
			}
		}
		values := make([]string, len(nodes))
		for i := range nodes {
			values[i] = fmt.Sprint(i)
		}
		o.send(values...)
		// Each keeps its message until the last one has its own, since it would get another
		// one otherwise.
		var got []string
		var all []*ingresstest.Item
		for _, r := range nodes {
			i := r.Next(t)
			got, all = append(got, string(i.Value)), append(all, i)
		}
		for _, i := range all {
			i.End(true)
		}
		slices.Sort(got)
		if !slices.Equal(got, values) {
			t.Errorf("the Nodes got %q, want one message each of %q", got, values)
		}
	})
}

// Another Node, which has other settings in the middle of a Rollout, can be
// quicker between the question and the creation.
func TestAnotherNodeCreatesTheConsumerFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		looks := 0
		j.info = func(h *host, line string) {
			if looks++; looks == 1 {
				h.reply(line, `{"error":{"code":404,"err_code":10014,"description":"consumer not found"}}`)
				return
			}
			h.reply(line, `{"created":"2027-01-01T00:00:00Z","config":`+strings.Replace(fitting, `"all"`, `"new"`, 1)+`}`)
		}
		j.creates = func(h *host, line string) {
			h.reply(line, `{"error":{"code":400,"err_code":10148,"description":"consumer already exists"}}`)
		}
		r := ingresstest.Read(t, j.bench("a:1"))
		r.Connected(t)
		if got := r.States(); len(got) != 1 {
			t.Errorf("the source said %v, want that it is connected", got)
		}
		j.next().give(1, "1")
		r.Next(t).End(true)
		j.word(1, "+ACK").confirm()
	})
}

// What another program created is used as it is, or not at all.
func TestAConsumerThatDoesNotFit(t *testing.T) {
	const fits = `"ack_policy":"explicit","ack_wait":30000000000,"filter_subject":"orders.>"`
	for name, tc := range map[string]struct{ config, want string }{
		"a push consumer":   {`{"deliver_subject":"out",` + fits + `}`, "is a push consumer"},
		"another subject":   {`{"ack_policy":"explicit","filter_subject":"orders.created"}`, `has the subjects "orders.created" and not "orders.>"`},
		"more subjects":     {`{"ack_policy":"explicit","filter_subjects":["orders.>","billing.>"]}`, `has the subjects "billing.> orders.>" and not "orders.>"`},
		"all subjects":      {`{"ack_policy":"explicit"}`, `has the subjects ">" and not "orders.>"`},
		"no acknowledgment": {`{"ack_policy":"none","filter_subject":"orders.>"}`, `has the acknowledgment policy "none"`},
		"one acknowledgment for all before": {
			`{"ack_policy":"all","filter_subject":"orders.>"}`, `has the acknowledgment policy "all"`,
		},
		"a limit of deliveries": {`{"max_deliver":5,` + fits + `}`, "has max_deliver 5"},
		"a short wait": {
			`{"ack_policy":"explicit","ack_wait":4999000000,"filter_subject":"orders.>"}`, "waits 4.999s for an acknowledgment, less than 5s",
		},
		"a short step of the back-off": {
			`{"backoff":[4000000000,60000000000],` + fits + `}`, "waits 4s for an acknowledgment",
		},
		"a priority group": {
			`{"priority_policy":"overflow","priority_groups":["far"],` + fits + `}`, "has priority groups",
		},
		"no values": {`{"headers_only":true,` + fits + `}`, "delivers the headers of a message without its value"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := newOrders(t)
				if name == "more subjects" {
					stream(t, o.js, jetstream.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>", "billing.>"}})
				}
				o.create(tc.config)
				before := o.config()
				r := ingresstest.Read(t, o.bench())
				why := r.Away(t)
				if !wiretest.Refused(why, messaging.ReasonConsumer) || !strings.Contains(why.Error(), `the consumer "billing" `+tc.want) {
					t.Errorf("state = %v, want that the consumer %s", why, tc.want)
				}
				if after := o.config(); after != before {
					t.Errorf("the Node changed the consumer from %s to %s", before, after)
				}
				// The operator takes it away, and the Node looks again.
				o.delete()
				r.Connected(t)
				o.send("1")
				r.Next(t).End(true)
			})
		})
	}
}

// A consumer that an operator created for the source works as it is.
func TestAConsumerThatFits(t *testing.T) {
	for name, tc := range map[string]struct {
		topics []string
		config string
	}{
		"its subjects in another order": {
			[]string{"orders.created", "orders.paid"}, `{"ack_policy":"explicit","filter_subjects":["orders.paid","orders.created"]}`,
		},
		"the shortest wait":       {[]string{"orders.>"}, `{"ack_policy":"explicit","filter_subject":"orders.>","ack_wait":5000000000}`},
		"all subjects":            {[]string{">"}, `{"ack_policy":"explicit"}`},
		"no limit of deliveries":  {[]string{"orders.>"}, `{"ack_policy":"explicit","filter_subject":"orders.>","max_deliver":-1}`},
		"a back-off":              {[]string{"orders.>"}, `{"ack_policy":"explicit","filter_subject":"orders.>","backoff":[5000000000,60000000000]}`},
		"limits for one request":  {[]string{"orders.>"}, `{"ack_policy":"explicit","filter_subject":"orders.>","max_batch":1,"max_expires":1000000000,"max_bytes":1024}`},
		"one message at a time":   {[]string{"orders.>"}, `{"ack_policy":"explicit","filter_subject":"orders.>","max_ack_pending":1}`},
		"an end without requests": {[]string{"orders.>"}, `{"ack_policy":"explicit","filter_subject":"orders.>","inactive_threshold":3600000000000}`},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := newOrders(t)
				o.create(tc.config)
				before := o.config()
				b := o.bench()
				b.Subscription.Topics, b.Subscription.MaxInFlight = tc.topics, 3
				r := ingresstest.Read(t, b)
				r.Connected(t)
				o.send("1", "2", "3")
				var got []string
				for range 3 {
					i := r.Next(t)
					got = append(got, string(i.Value))
					i.End(true)
				}
				slices.Sort(got)
				if !slices.Equal(got, []string{"1", "2", "3"}) {
					t.Errorf("Work got %q, want each message once", got)
				}
				r.Pass(t, "through with all messages", func() bool { return o.unconfirmed() == 0 })
				if after := o.config(); after != before {
					t.Errorf("the Node changed the consumer from %s to %s", before, after)
				}
			})
		})
	}
}

// Why a source has no consumer is what its operator can do something about.
func TestWhyThereIsNoConsumer(t *testing.T) {
	for name, tc := range map[string]struct {
		options *server.Options
		stream  *jetstream.StreamConfig
		change  func(s *ingress.Subscription)
		want    messaging.Reason
	}{
		"a server without JetStream": {
			options: &server.Options{}, want: messaging.ReasonUnknownStream,
		},
		"subjects that overlap": {
			change: func(s *ingress.Subscription) { s.Topics = []string{"orders.>", "orders.paid"} }, want: messaging.ReasonConsumer,
		},
		"no more consumers": {
			stream: &jetstream.StreamConfig{MaxConsumers: 1}, want: messaging.ReasonQuota,
		},
		"a work queue from the latest message": {
			stream: &jetstream.StreamConfig{Retention: jetstream.WorkQueuePolicy},
			change: func(s *ingress.Subscription) { s.Start = v1alpha1.EventStartLatest }, want: messaging.ReasonConsumer,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := newOrders(t)
				address := addressOf(o.Server)
				if tc.options != nil {
					other := run(t, tc.options)
					address = addressOf(other)
					o.door = doorTo(other)
				}
				if tc.stream != nil {
					o.hide(true)
					tc.stream.Name, tc.stream.Subjects = "ORDERS", []string{"orders.>"}
					stream(t, o.js, *tc.stream)
				}
				if tc.want == messaging.ReasonQuota {
					if _, err := o.js.CreateConsumer(t.Context(), "ORDERS", jetstream.ConsumerConfig{Durable: "other"}); err != nil {
						t.Fatal(err)
					}
				}
				b := o.bench()
				b.Subscription.Addresses = []string{address}
				if tc.change != nil {
					tc.change(&b.Subscription)
				}
				if why := ingresstest.Read(t, b).Away(t); !wiretest.Refused(why, tc.want) {
					t.Errorf("state = %v, want %v", why, tc.want)
				}
			})
		})
	}
}

// A work queue gives each message to one consumer and has it until then.
func TestAWorkQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOrders(t)
		o.hide(true)
		st := stream(t, o.js, jetstream.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>"}, Retention: jetstream.WorkQueuePolicy})
		r := ingresstest.Read(t, o.bench())
		r.Connected(t)
		o.send("1", "2")
		for range 2 {
			r.Next(t).End(true)
		}
		r.Pass(t, "through with the queue", func() bool {
			i, err := st.Info(t.Context())
			return err == nil && i.State.Msgs == 0
		})
	})
}

func TestUnusable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			code jetstream.ErrorCode
			http int
			want messaging.Reason
		}{
			{10059, 404, messaging.ReasonUnknownStream}, // stream not found
			{10039, 503, messaging.ReasonUnknownStream}, // JetStream not enabled for account
			{10076, 503, messaging.ReasonUnknownStream}, // JetStream not enabled
			{10093, 400, messaging.ReasonUnknownTopic},  // consumer filter subject is not a valid subset of the interest subjects
			{10026, 400, messaging.ReasonQuota},         // maximum consumers limit reached
			{10002, 400, messaging.ReasonQuota},         // resource limits exceeded for account
			{10023, 503, messaging.ReasonQuota},         // insufficient resources
			{10028, 500, messaging.ReasonQuota},         // insufficient memory resources available
			{10047, 500, messaging.ReasonQuota},         // insufficient storage resources available
			{10120, 400, messaging.ReasonQuota},         // no JetStream default or applicable tiered limit present
			{10014, 404, messaging.ReasonBusy},          // consumer not found
			{10013, 400, messaging.ReasonBusy},          // consumer name already in use
			{10105, 400, messaging.ReasonBusy},          // consumer already exists and is still active
			{10148, 400, messaging.ReasonBusy},          // consumer already exists
			{10008, 503, messaging.ReasonBusy},          // JetStream system temporarily unavailable
			{10118, 500, messaging.ReasonBusy},          // stream is offline
			{10119, 500, messaging.ReasonBusy},          // consumer is offline
			{10167, 429, messaging.ReasonBusy},          // too many requests
			{10138, 400, messaging.ReasonConsumer},      // consumer subject filters cannot overlap
			{10099, 400, messaging.ReasonConsumer},      // multiple non-filtered consumers not allowed on workqueue stream
		} {
			err := unusable(&jetstream.APIError{Code: tc.http, ErrorCode: tc.code, Description: "the words of the server"})
			if !wiretest.Refused(err, tc.want) || !strings.Contains(err.Error(), fmt.Sprintf(`"the words of the server" (%d)`, tc.code)) {
				t.Errorf("unusable(%d) = %v, want %v", tc.code, err, tc.want)
			}
		}
	})
}

// One subject is all that a consumer of an older server has.
func TestAnOldServer(t *testing.T) {
	for name, tc := range map[string]struct {
		greeting string
		topics   []string
		want     messaging.Reason
	}{
		"several subjects before NATS 2.10": {
			`INFO {"server_id":"S","version":"2.9.25","proto":1,"headers":true,"max_payload":1048576}`,
			[]string{"orders.created", "orders.paid"},
			messaging.ReasonConsumer,
		},
		"one subject before NATS 2.10": {
			`INFO {"server_id":"S","version":"2.9.25","proto":1,"headers":true,"max_payload":1048576}`, []string{"orders.>"}, messaging.ReasonNone,
		},
		"several subjects of a version that nobody can read": {
			`INFO {"server_id":"S","version":"next","proto":1,"headers":true,"max_payload":1048576}`,
			[]string{"orders.created", "orders.paid"},
			messaging.ReasonNone,
		},
		"no JetStream before NATS 2.2": {
			`INFO {"server_id":"S","version":"2.1.9","proto":1,"max_payload":1048576}`, []string{"orders.>"}, messaging.ReasonUnknownStream,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j := newJet(t, "a:1")
				j.greeting, j.config = tc.greeting, ""
				b := j.bench("a:1")
				b.Subscription.Topics = tc.topics
				r := ingresstest.Read(t, b)
				if tc.want == messaging.ReasonNone {
					r.Connected(t)
					return
				}
				if why := r.Away(t); !wiretest.Refused(why, tc.want) {
					t.Errorf("state = %v, want %v", why, tc.want)
				}
			})
		})
	}
}

func TestOpenConsumerRefusesSettings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for name, change := range map[string]func(s *ingress.Subscription){
			"no address":                 func(s *ingress.Subscription) { s.Addresses = nil },
			"no subject":                 func(s *ingress.Subscription) { s.Topics = nil },
			"no message at a time":       func(s *ingress.Subscription) { s.MaxInFlight = 0 },
			"no stream":                  func(s *ingress.Subscription) { s.Stream = "" },
			"a stream with a dot":        func(s *ingress.Subscription) { s.Stream = "a.b" },
			"a group with a blank":       func(s *ingress.Subscription) { s.Group = "a b" },
			"a group with a wildcard":    func(s *ingress.Subscription) { s.Group = "a*" },
			"a group with a slash":       func(s *ingress.Subscription) { s.Group = "a/b" },
			"a group with a line end":    func(s *ingress.Subscription) { s.Group = "a\r\nPING" },
			"a group that is too long":   func(s *ingress.Subscription) { s.Group = strings.Repeat("g", 256) },
			"a subject with a blank":     func(s *ingress.Subscription) { s.Topics = []string{"a b"} },
			"a subject with a line end":  func(s *ingress.Subscription) { s.Topics = []string{"a\r\nPING"} },
			"a subject with a gap":       func(s *ingress.Subscription) { s.Topics = []string{"a..b"} },
			"a subject that is none":     func(s *ingress.Subscription) { s.Topics = []string{"a", ""} },
			"a part of a token for all":  func(s *ingress.Subscription) { s.Topics = []string{"orders.a*"} },
			"the rest in the middle":     func(s *ingress.Subscription) { s.Topics = []string{"orders.>.paid"} },
			"a subject that is too long": func(s *ingress.Subscription) { s.Topics = []string{strings.Repeat("s", 2049)} },
			"a wrong seed":               func(s *ingress.Subscription) { s.SignIn.NKey = value("SUAnonsense") },
		} {
			s := subscription(nil, &door{}, "a:1")
			change(&s)
			if c, err := OpenConsumer(s); err == nil {
				c.Close(wiretest.Canceled())
				t.Errorf("%s: OpenConsumer takes it", name)
			}
		}
	})
}

// What a message of JetStream says of itself goes to Work, whichever form of the
// reply subject the server has.
func TestMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := time.Date(2026, 12, 31, 23, 59, 59, 7, time.UTC)
		for name, reply := range map[string]string{
			"without a domain": fmt.Sprintf("$JS.ACK.ORDERS.billing.2.17.18.%d.5", at.UnixNano()),
			"with a domain":    fmt.Sprintf("$JS.ACK.hub.ACCOUNT.ORDERS.billing.2.17.18.%d.5.token", at.UnixNano()),
		} {
			m := &nats.Msg{
				Subject: "orders.created", Reply: reply, Sub: &nats.Subscription{},
				Header: nats.Header{"x-b": {"2", "1"}, "Nats-Msg-Id": {"id-1"}, "x-a": {""}},
			}
			meta, err := m.Metadata()
			if err != nil {
				t.Fatal(err)
			}
			got := message(m, meta)
			headers := []messaging.Header{{Name: "Nats-Msg-Id", Value: "id-1"}, {Name: "x-a", Value: ""}, {Name: "x-b", Value: "2"}, {Name: "x-b", Value: "1"}}
			if got.Topic != "orders.created" || got.Position != "ORDERS/17" || !got.Time.Equal(at) || got.Time.Location() != time.UTC || !slices.Equal(got.Headers, headers) {
				t.Errorf("%s: message = %+v", name, got)
			}
			if got.Value == nil || got.Key != nil || got.ContentType != "" || got.ID() != "id-1" {
				t.Errorf("%s: message = %+v, want a value of no bytes and what NATS does not have left out", name, got)
			}
		}
	})
}

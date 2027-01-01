// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// brokerKind is a protocol of event sources, with the broker in memory that works like
// one of it and what separates the levels of its topics.
type brokerKind struct {
	protocol  v1alpha1.UpstreamProtocol
	kind      ingresstest.Kind
	separator string
}

func kafkaKind() brokerKind {
	return brokerKind{v1alpha1.UpstreamProtocolKafka, ingresstest.Kafka, "."}
}

func natsKind() brokerKind {
	return brokerKind{v1alpha1.UpstreamProtocolNATS, ingresstest.JetStream, "."}
}

func mqttKind() brokerKind {
	return brokerKind{v1alpha1.UpstreamProtocolMQTT, ingresstest.MQTT, "/"}
}

// source returns the line of the event source called name, which reads messageOf name, with
// the fields more.
func (k brokerKind) source(name, more string) string {
	reads := "[" + name + ".created], group: shop"
	switch k.kind {
	case ingresstest.JetStream:
		reads = "[\"" + name + ".>\"], group: shop-" + name + ", stream: SHOP"
	case ingresstest.MQTT:
		reads = "[\"" + name + "/#\"], group: shop"
	default:
	}
	return "    - {name: " + name + ", upstream: events, topics: " + reads + more + "}\n"
}

// messageOf returns a message with a topic that the event source called name reads.
func (k brokerKind) messageOf(name, value string) ingress.Message {
	return ingress.Message{Topic: name + k.separator + "created", Value: []byte(value)}
}

// requestOf returns what a taker has of that message.
func (k brokerKind) requestOf(name, value string) string {
	return "POST /" + name + k.separator + "created " + value
}

// taker is an HTTP Upstream that keeps what it gets.
type taker struct {
	addr string

	mu  sync.Mutex
	got []string
}

// newTaker returns a taker that answers with the status which answer returns for the body of a
// request, whose context is ctx, or always with 200 when answer is nil.
func newTaker(t *testing.T, answer func(ctx context.Context, body string) int) *taker {
	t.Helper()
	k := &taker{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		k.mu.Lock()
		k.got = append(k.got, r.Method+" "+r.URL.Path+" "+string(body))
		k.mu.Unlock()
		if answer != nil {
			w.WriteHeader(answer(r.Context(), string(body)))
		}
	}))
	t.Cleanup(s.Close)
	k.addr = s.Listener.Addr().String()
	return k
}

// requests returns the requests so far, each as its method, its path and its body.
func (k *taker) requests() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.got)
}

// reading is what the Bundle of a Node has that reads event sources.
type reading struct {
	brokerKind
	// sources are their lines, and names what the Route messages takes the messages of.
	sources, names string
	// events are further lines of the spec of the Upstream events, which they read from,
	// and more are further resources.
	events string
	more   []string
	// alone leaves the listener web out.
	alone bool
}

// read replaces the Bundle, atomically, with one whose Route messages sends the messages
// of the event sources to the HTTP Upstream of f. An attempt has longer than a Drain, since
// its time runs on the process clock, which these tests move through one.
func (f fixture) read(t *testing.T, r reading) {
	t.Helper()
	listeners := "  listeners:\n    - name: web\n      protocol: http\n      port: " + strconv.Itoa(f.webPort) + "\n"
	if r.alone {
		listeners = ""
	}
	docs := append([]string{
		"kind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: " + strconv.Itoa(f.adminPort) + "\n" + listeners + "  eventSources:\n" + r.sources,
		"kind: Upstream\nmetadata:\n  name: events\nspec:\n  protocol: " + string(r.protocol) + "\n  endpoints:\n    - address: \"127.0.0.1:4222\"\n" + r.events,
		"kind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: http\n  endpoints:\n    - address: \"" + f.upstream + "\"\n",
		"kind: Route\nmetadata:\n  name: messages\nspec:\n  eventSources: [" + r.names + "]\n  match:\n    topic: \"{all...}\"\n  timeout: 120s\n  upstreams:\n    - name: orders\n",
	}, r.more...)
	for i := range docs {
		docs[i] = "apiVersion: ruralz/v1beta1\n" + docs[i]
	}
	tmp := f.bundle + ".tmp"
	writeFile(t, tmp, strings.Join(docs, "---\n"))
	if err := os.Rename(tmp, f.bundle); err != nil {
		t.Fatal(err)
	}
}

// launchReader starts a Node on f whose event sources read from reads, and which
// publishes to publishes.
func (f fixture) launchReader(t *testing.T, reads *ingresstest.Broker, publishes *messagingtest.Broker, adjust ...func(*process)) *testNode {
	t.Helper()
	preview := milestone.Preview()
	const kafka, nats, mqtt = v1alpha1.UpstreamProtocolKafka, v1alpha1.UpstreamProtocolNATS, v1alpha1.UpstreamProtocolMQTT
	return startNode(t, f.env(nil), append([]func(*process){func(p *process) {
		p.serving = &preview
		p.brokers = map[v1alpha1.UpstreamProtocol]messaging.Open{kafka: publishes.Open, nats: publishes.Open, mqtt: publishes.Open}
		p.consumers = map[v1alpha1.UpstreamProtocol]ingress.Open{kafka: reads.Open, nats: reads.Open, mqtt: reads.Open}
	}}, adjust...)...)
}

// startReader is launchReader for a Node that it returns once that is ready and a source
// takes messages.
func (f fixture) startReader(t *testing.T, reads *ingresstest.Broker, publishes *messagingtest.Broker, adjust ...func(*process)) *testNode {
	t.Helper()
	n := f.launchReader(t, reads, publishes, adjust...)
	n.eventually("/readyz ready", f.ready(t))
	n.eventually("the source to take messages", reads.Taking)
	return n
}

// ready returns what reports whether /readyz says ready.
func (f fixture) ready(t *testing.T) func() bool {
	return func() bool {
		code, _, _ := get(t.Context(), f.adminURL(admin.PathReadyz), false)
		return code == http.StatusOK
	}
}

// shows waits until /metrics has each of lines.
func (f fixture) shows(t *testing.T, n *testNode, lines ...string) {
	t.Helper()
	// Scrapes share what one of them gathered, for a window of the process clock.
	n.eventually(strings.Join(lines, " and "), func() bool {
		_, _, metrics := get(t.Context(), f.adminURL(admin.PathMetrics), true)
		return !slices.ContainsFunc(lines, func(line string) bool { return !strings.Contains(metrics, "\n"+line+"\n") })
	})
}

// hides waits until /metrics, which has other lines then, has text nowhere.
func (f fixture) hides(t *testing.T, n *testNode, text string) {
	t.Helper()
	n.eventually("/metrics without "+text, func() bool {
		_, _, metrics := get(t.Context(), f.adminURL(admin.PathMetrics), true)
		return strings.Contains(metrics, "\nruralz_") && !strings.Contains(metrics, text)
	})
}

// down returns the lines of /metrics that say whether an event source and whether a broker
// that the Node publishes to degrades it.
func down(source, broker bool) []string {
	value := map[bool]string{true: "1", false: "0"}
	return []string{
		`ruralz_node_degraded_info{reason="event_source_down"} ` + value[source], `ruralz_node_degraded_info{reason="broker_unreachable"} ` + value[broker],
	}
}

// drains sends the stop signal and returns once the event sources of the Node take no
// further message from reads.
func (n *testNode) drains(reads *ingresstest.Broker) {
	n.t.Helper()
	n.cancel()
	n.still("the sources to take nothing more", func() bool { return !reads.Taking() })
}

// over stops the Node, which has to end well, and checks that nothing of its event sources
// is left.
func (n *testNode) over(reads *ingresstest.Broker) {
	n.t.Helper()
	if code := n.stop(); code != ExitOK {
		n.t.Errorf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
	}
	for _, r := range records(n.logs.String(), "drain step failed") {
		n.t.Errorf("the Drain failed to end the %v: %v", r["step"], r["error"])
	}
	if cs := reads.Consumers(); len(cs) != 0 {
		n.t.Errorf("%d consumers are open after the Node ended", len(cs))
	}
	if working() {
		n.t.Error("a goroutine of an event source runs after the Node ended")
	}
}

// working reports whether a goroutine of an event source runs. The one that watches them all
// is none: it is there for as long as the Node.
func working() bool {
	const pkg = "/internal/gateway/eventsource."
	buf := make([]byte, 16<<20)
	return slices.ContainsFunc(strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n"), func(stack string) bool {
		return strings.Contains(stack, pkg) && !strings.Contains(stack, pkg+"(*Engine).Run(")
	})
}

// TestRunReadsEventSources checks a Node end to end for each kind of broker
// (docs/architecture/07-multi-protocol.md "Topic ingress"). Its source connects while the
// Node boots, under its node.id. A message becomes a request, and is confirmed once the
// Upstream has answered that. A broker that goes away degrades the Node, whose log and
// metrics say so until it is back, and which stays ready.
func TestRunReadsEventSources(t *testing.T) {
	for _, k := range []brokerKind{kafkaKind(), natsKind(), mqttKind()} {
		t.Run(string(k.protocol), func(t *testing.T) {
			b, up := ingresstest.NewBroker(t, k.kind, 2), newTaker(t, nil)
			f := newFixture(t, up.addr)
			f.read(t, reading{brokerKind: k, sources: k.source("orders", ""), names: "orders"})
			n := f.startReader(t, b, messagingtest.NewBroker())
			id, _ := records(n.logs.String(), "ruralzd starting")[0]["node_id"].(string)
			if cs := b.Consumers(); len(cs) != 1 || id == "" || cs[0].Subscription.Node != id {
				t.Fatalf("the broker has %d consumers, want one of the Node %q", len(cs), id)
			}

			b.Publish(1, k.messageOf("orders", "an order"))
			n.still("the message to be confirmed", func() bool { return len(b.Unconfirmed()) == 0 })
			if got := up.requests(); !slices.Equal(got, []string{k.requestOf("orders", "an order")}) {
				t.Errorf("the Upstream got %q, want the order once", got)
			}
			// A source of Kafka has the memory that it fetches into for as long as it runs,
			// and a message that has ended has none.
			buffered := "0"
			if k.kind == ingresstest.Kafka {
				buffered = "1.6777216e+07"
			}
			f.shows(t, n, `ruralz_ingress_messages_total{listener="orders",protocol="`+string(k.protocol)+`",result="done"} 1`, "ruralz_node_buffered_bytes "+buffered)

			says := func(msg string, times int, isDown bool) {
				t.Helper()
				n.eventually("the line of the log", func() bool { return len(records(n.logs.String(), msg)) == times })
				if r := records(n.logs.String(), msg)[times-1]; r["component"] != componentEventSource || r["event_source"] != "orders" {
					t.Errorf("the log has %v, want the component and the source", r)
				}
				f.shows(t, n, down(isDown, false)...)
				if !f.ready(t)() {
					t.Error("the Node is not ready")
				}
			}
			says("event source takes messages", 1, false)
			b.Stop(nil)
			says("event source takes no messages", 1, true)
			b.Start()
			says("event source takes messages", 2, false)

			var body adminapi.Upstreams
			_, _, text := get(t.Context(), f.adminURL(admin.PathUpstreams), true)
			if err := json.Unmarshal([]byte(text), &body); err != nil || len(body.Upstreams) != 2 || body.Upstreams[0].Name != "events" || body.Upstreams[0].Broker != nil {
				t.Errorf("/debug/upstreams = %s, want the Upstream that is only read without what it publishes", text)
			}
			n.over(b)
		})
	}
}

// TestRunShowsWhatWaits checks ruralz_ingress_lag_messages on a whole Node
// (docs/architecture/10-observability.md "Ruralz Gateway metrics"). It has the messages that
// nobody is done with, goes on over a Hot Reload, and has no series while the broker is away,
// nor for a protocol whose brokers never say how many wait.
func TestRunShowsWhatWaits(t *testing.T) {
	for _, k := range []brokerKind{kafkaKind(), natsKind(), mqttKind()} {
		t.Run(string(k.protocol), func(t *testing.T) {
			answer := make(chan struct{})
			up := newTaker(t, func(ctx context.Context, _ string) int {
				select {
				case <-answer:
				case <-ctx.Done():
				}
				return http.StatusOK
			})
			b, f := ingresstest.NewBroker(t, k.kind, 2), newFixture(t, up.addr)
			f.read(t, reading{brokerKind: k, sources: k.source("orders", ""), names: "orders"})
			n := f.startReader(t, b, messagingtest.NewBroker())
			labels := `{listener="orders",protocol="` + string(k.protocol) + `"`
			lag := func(messages string) {
				t.Helper()
				if k.kind == ingresstest.MQTT {
					f.shows(t, n, `ruralz_ingress_messages_total`+labels+`,result="done"} 0`)
					f.hides(t, n, "ruralz_ingress_lag_messages{")
					return
				}
				f.shows(t, n, "ruralz_ingress_lag_messages"+labels+"} "+messages)
			}
			lag("0")
			for _, value := range []string{"first", "second", "third"} {
				b.Publish(0, k.messageOf("orders", value))
			}
			n.still("the first message at its Upstream", func() bool { return len(up.requests()) == 1 })
			lag("3")
			f.read(t, reading{brokerKind: k, sources: k.source("orders", ", attempts: 7"), names: "orders"})
			n.eventually("the next Revision", func() bool { return len(records(n.logs.String(), "revision activated")) == 2 })
			b.Publish(0, k.messageOf("orders", "fourth"))
			lag("4")
			b.Stop(nil)
			f.hides(t, n, "ruralz_ingress_lag_messages{")
			b.Start()
			lag("4")
			close(answer)
			n.still("the messages to be confirmed", func() bool { return len(b.Unconfirmed()) == 0 })
			if k.kind != ingresstest.MQTT {
				lag("0")
			}
			n.over(b)
		})
	}
}

// TestRunShowsEventSources checks /debug/event-sources on a whole Node
// (docs/architecture/03-data-plane.md "Admin endpoints"). It has the event sources of the
// active Revision: why one takes no messages while its broker is away, and the message at
// which one stands still, until the Upstream takes that.
func TestRunShowsEventSources(t *testing.T) {
	times := regexp.MustCompile(`"since":"2[^"]+Z"`)
	for _, k := range []brokerKind{kafkaKind(), natsKind(), mqttKind()} {
		t.Run(string(k.protocol), func(t *testing.T) {
			var takes atomic.Bool
			up := newTaker(t, func(context.Context, string) int {
				if takes.Load() {
					return http.StatusOK
				}
				return http.StatusUnprocessableEntity
			})
			b, f := ingresstest.NewBroker(t, k.kind, 1), newFixture(t, up.addr)
			n := f.launchReader(t, b, messagingtest.NewBroker())
			n.eventually("/readyz ready", f.ready(t))
			// shows waits by wait until the body of the endpoint has these sources.
			shows := func(wait func(string, func() bool), sources ...adminapi.EventSourceInfo) {
				t.Helper()
				want, err := json.Marshal(adminapi.EventSources{EventSources: append([]adminapi.EventSourceInfo{}, sources...)})
				if err != nil {
					t.Fatal(err)
				}
				wait(string(want), func() bool {
					code, _, text := get(t.Context(), f.adminURL(admin.PathEventSources), true)
					return code == http.StatusOK && times.ReplaceAllString(strings.TrimSpace(text), `"since":"then"`) == string(want)
				})
			}
			shows(n.still)

			b.Stop(nil)
			f.read(t, reading{brokerKind: k, sources: k.source("orders", ""), names: "orders"})
			then, connect, topic := "then", "connect", k.messageOf("orders", "").Topic
			s := adminapi.EventSourceInfo{
				Name: "orders", Upstream: "events", Protocol: string(k.protocol), Group: "shop", Since: &then, ErrorKind: &connect, Held: []adminapi.HeldInfo{},
				Partitions: []adminapi.PartitionInfo{{}},
			}
			// at is how far the group is in the one partition of a Kafka.
			at := func(next, end int64) []adminapi.PartitionInfo {
				return []adminapi.PartitionInfo{{Topic: &topic, Partition: new(int32), NextOffset: &next, EndOffset: &end}}
			}
			switch k.kind {
			case ingresstest.Kafka:
				s.Partitions = []adminapi.PartitionInfo{}
			case ingresstest.JetStream:
				s.Group = "shop-orders"
			default:
			}
			shows(n.eventually, s)

			b.Start()
			s.Reading, s.ErrorKind = true, nil
			if k.kind != ingresstest.MQTT {
				s.Lag = new(int64)
			}
			if k.kind == ingresstest.Kafka {
				s.Partitions = at(0, 0)
			}
			shows(n.eventually, s)

			b.Publish(0, k.messageOf("orders", "an order"))
			poisoned, one, status := s, int64(1), http.StatusUnprocessableEntity
			poisoned.AtWork, poisoned.Paused, poisoned.Partitions = 1, 1, []adminapi.PartitionInfo{{Topic: &topic}}
			why := adminapi.StoppedInfo{Since: &then, Cause: adminapi.StoppedPoison, Status: &status, Attempts: 1}
			switch position := "orders.created/0/0"; k.kind {
			case ingresstest.Kafka:
				poisoned.Lag, poisoned.Partitions, why.Position = &one, at(0, 1), &position
			case ingresstest.JetStream:
				position = "events/1"
				poisoned.Lag, why.Position = &one, &position
			default:
			}
			poisoned.Partitions[0].Stopped = &why
			shows(n.still, poisoned)

			takes.Store(true)
			f.read(t, reading{brokerKind: k, sources: k.source("orders", ", attempts: 7"), names: "orders"})
			if k.kind == ingresstest.Kafka {
				s.Partitions = at(1, 1)
			}
			shows(n.eventually, s)
			f.write(t, "/")
			shows(n.eventually)
			n.over(b)
		})
	}
}

// TestRunWithoutListeners checks the Node of a Gateway that has event sources and no listener
// (docs/architecture/02-configuration-model.md "Gateway"). It is ready, works off the messages
// and takes no connection of a client. A Hot Reload can give it a listener and take that away
// again, which changes nothing for its source, and its Drain ends as any other.
func TestRunWithoutListeners(t *testing.T) {
	k := kafkaKind()
	b, up := ingresstest.NewBroker(t, k.kind, 1), newTaker(t, nil)
	f := newFixture(t, up.addr)
	alone := reading{brokerKind: k, sources: k.source("orders", ""), names: "orders", alone: true}
	f.read(t, alone)
	n := f.startReader(t, b, messagingtest.NewBroker())
	consumer := b.Consumers()
	var want []string
	works := func(value string) {
		t.Helper()
		b.Publish(0, k.messageOf("orders", value))
		n.still("the message "+value+" to be confirmed", func() bool { return len(b.Unconfirmed()) == 0 })
		if want = append(want, k.requestOf("orders", value)); !slices.Equal(up.requests(), want) {
			t.Errorf("the Upstream got %q, want %q", up.requests(), want)
		}
	}
	f.refuses(t, n)
	works("first")

	f.read(t, reading{brokerKind: k, sources: alone.sources, names: alone.names, more: []string{
		"kind: Route\nmetadata:\n  name: requests\nspec:\n  match:\n    path: {prefix: /}\n  upstreams:\n    - name: orders\n",
	}})
	n.eventually("the new listener to answer", func() bool {
		code, _ := f.post(t.Context(), "by hand")
		return code == http.StatusOK
	})
	want = append(want, "POST /orders by hand")
	works("second")

	f.read(t, alone)
	n.eventually("the listener to be gone", func() bool {
		code, _ := f.post(t.Context(), "")
		if code == http.StatusOK {
			want = append(want, "POST /orders ")
		}
		return code == 0
	})
	works("third")
	if now := b.Consumers(); len(now) != 1 || now[0] != consumer[0] {
		t.Errorf("the broker has %d consumers, want the one of the start", len(now))
	}
	n.over(b)
}

// TestRunDrainsEventSources checks what a Drain means for a message at work
// (docs/architecture/07-multi-protocol.md "Limits of an event source"). No other one comes
// from its start on. The message goes on, whatever else of the Node has ended by then, and
// is confirmed, or it is cut off 2 s before the deadline and comes again elsewhere.
func TestRunDrainsEventSources(t *testing.T) {
	for _, k := range []brokerKind{kafkaKind(), natsKind(), mqttKind()} {
		for name, ends := range map[string]bool{"a message that ends": true, "a message that does not end": false} {
			t.Run(string(k.protocol)+" "+name, func(t *testing.T) {
				answer, cut := make(chan struct{}), make(chan struct{}, 1)
				up := newTaker(t, func(ctx context.Context, _ string) int {
					select {
					case <-answer:
					case <-ctx.Done():
						cut <- struct{}{}
					}
					return http.StatusOK
				})
				b, f := ingresstest.NewBroker(t, k.kind, 2), newFixture(t, up.addr)
				f.read(t, reading{brokerKind: k, sources: k.source("orders", ""), names: "orders"})
				n := f.startReader(t, b, messagingtest.NewBroker())
				b.Publish(0, k.messageOf("orders", "first"))
				n.still("the message at its Upstream", func() bool { return len(up.requests()) == 1 })
				n.drains(b)
				b.Publish(1, k.messageOf("orders", "second"))

				var left []string
				if k.kind != ingresstest.MQTT {
					// Of MQTT nothing stays for a group without a subscription.
					left = []string{"second"}
				}
				if ends {
					n.clk.Advance(drain.AcceptWindow + drain.JitterWindow)
					f.refuses(t, n)
					close(answer)
				} else {
					n.clk.Advance(drain.AcceptWindow + drain.Deadline - ingress.LeaveTime - time.Millisecond)
					f.refuses(t, n)
					select {
					case <-cut:
						t.Error("the message was cut off while it had time")
					default:
					}
					n.clk.Advance(time.Millisecond)
					select {
					case <-cut:
					case <-time.After(realBound):
						t.Fatalf("the message still runs 2 s before the deadline\n%s", n.logs.String())
					}
					if k.kind != ingresstest.MQTT {
						left = []string{"first", "second"}
					}
				}
				n.still("the source to leave", func() bool { return !working() })
				if len(records(n.logs.String(), "drain deadline reached")) != 0 {
					t.Error("the source left after the Drain deadline")
				}
				var got []string
				for _, m := range b.Unconfirmed() {
					got = append(got, string(m.Value))
				}
				if !slices.Equal(got, left) {
					t.Errorf("the broker still has %q, want %q", got, left)
				}
				n.over(b)
				if got := up.requests(); !slices.Equal(got, []string{k.requestOf("orders", "first")}) {
					t.Errorf("the Upstream got %q, want the first message once", got)
				}
			})
		}
	}
}

// refuses waits until the Node listens on its client port no more.
func (f fixture) refuses(t *testing.T, n *testNode) {
	t.Helper()
	n.still("the listener to close", func() bool {
		code, _ := f.post(t.Context(), "")
		return code == 0
	})
}

// TestRunServesMessagesInTheDrain checks what an MQTT broker still has for a Node as that
// drains (docs/architecture/07-multi-protocol.md "Reading an MQTT broker"): it comes to the
// Node, which gives it all the attempts that it needs, also once every listener has shut
// down, since nothing but the Drain deadline refuses an attempt.
func TestRunServesMessagesInTheDrain(t *testing.T) {
	k, answers := mqttKind(), make(chan int)
	up := newTaker(t, func(ctx context.Context, _ string) int {
		select {
		case status := <-answers:
			return status
		case <-ctx.Done():
			return http.StatusServiceUnavailable
		}
	})
	b, f := ingresstest.NewBroker(t, k.kind, 0), newFixture(t, up.addr)
	f.read(t, reading{brokerKind: k, sources: k.source("orders", ""), names: "orders"})
	n := f.startReader(t, b, messagingtest.NewBroker())
	b.Publish(0, k.messageOf("orders", "first"))
	b.Publish(0, k.messageOf("orders", "second"))
	n.still("the first message at its Upstream", func() bool { return len(up.requests()) == 1 })
	n.drains(b)
	n.clk.Advance(drain.AcceptWindow + drain.JitterWindow)
	f.refuses(t, n)

	answer := func(status int) {
		t.Helper()
		select {
		case answers <- status:
		case <-time.After(realBound):
			t.Fatalf("no request waits for its answer\n%s", n.logs.String())
		}
	}
	answer(http.StatusOK)
	n.still("the second message at its Upstream", func() bool { return len(up.requests()) == 2 })
	answer(http.StatusServiceUnavailable)
	n.eventually("its second attempt", func() bool { return len(up.requests()) == 3 })
	answer(http.StatusOK)
	n.still("the source to leave", func() bool { return !working() })
	if got := b.Unconfirmed(); len(got) != 0 || len(records(n.logs.String(), "drain deadline reached")) != 0 {
		t.Errorf("the broker still has %+v as the source leaves, want nothing before the Drain deadline", got)
	}
	n.over(b)
	want := []string{k.requestOf("orders", "first"), k.requestOf("orders", "second"), k.requestOf("orders", "second")}
	if got := up.requests(); !slices.Equal(got, want) {
		t.Errorf("the Upstream got %q, want %q", got, want)
	}
}

// TestRunReadsAndPublishesAtOneBroker checks an Upstream that an event source reads from,
// that takes its dead letters and that a Route publishes to
// (docs/architecture/07-multi-protocol.md "Connections to brokers"). The Node has a
// connection for each of the two ways, and says of each alone that it is lost.
func TestRunReadsAndPublishesAtOneBroker(t *testing.T) {
	k := natsKind()
	up := newTaker(t, func(context.Context, string) int { return http.StatusBadRequest })
	reads, publishes, f := ingresstest.NewBroker(t, k.kind, 0), messagingtest.NewBroker(), newFixture(t, up.addr)
	f.read(t, reading{
		brokerKind: k, sources: k.source("orders", ", onPoison: {action: dead-letter, upstream: events}"), names: "orders", events: "  messaging:\n    topic: rejected\n",
		more: []string{"kind: Route\nmetadata:\n  name: publish\nspec:\n  match:\n    path:\n      prefix: /orders\n  upstreams:\n    - name: events\n"},
	})
	n := f.startReader(t, reads, publishes)
	if code, text := f.post(t.Context(), "a request"); code != http.StatusAccepted {
		t.Fatalf("the Node answered %d %q, want 202", code, text)
	}
	reads.Publish(0, k.messageOf("orders", "a message"))
	n.still("the message to be confirmed", func() bool { return len(reads.Unconfirmed()) == 0 })
	var got []string
	for _, m := range publishes.Received() {
		text := m.Topic + " " + string(m.Value)
		for _, h := range m.Headers {
			if strings.HasPrefix(h.Name, "ruralz-dead-letter-") {
				text += " " + strings.TrimPrefix(h.Name, "ruralz-dead-letter-") + ":" + h.Value
			}
		}
		got = append(got, text)
	}
	if want := []string{"rejected a request", "rejected a message source:orders topic:orders.created attempts:1 position:events/1 status:400"}; !slices.Equal(got, want) {
		t.Errorf("the broker got %q, want %q", got, want)
	}
	if c, p := len(reads.Consumers()), len(publishes.Clients()); c != 1 || p != 1 {
		t.Errorf("%d consumers and %d publishers are open, want one of each", c, p)
	}
	f.shows(t, n, `ruralz_ingress_messages_total{listener="orders",protocol="nats",result="dead_letter"} 1`, "ruralz_node_buffered_bytes 0")

	reads.Stop(nil)
	f.shows(t, n, down(true, false)...)
	reads.Start()
	publishes.Stop(nil)
	f.shows(t, n, down(false, true)...)
	publishes.Start()
	f.shows(t, n, down(false, false)...)
	n.over(reads)
	if p := len(publishes.Clients()); p != 0 {
		t.Errorf("%d publishers are open after the Node ended", p)
	}
}

// TestRunReloadsEventSources checks a Hot Reload
// (docs/architecture/07-multi-protocol.md "Limits of an event source"). A source that the
// new Revision adds starts, one that it has as before goes on with its connection, and one
// that it leaves out ends and takes its series with it. A Revision with a source that the
// Node cannot read changes nothing.
func TestRunReloadsEventSources(t *testing.T) {
	k := natsKind()
	b, up := ingresstest.NewBroker(t, k.kind, 0), newTaker(t, nil)
	f := newFixture(t, up.addr)
	orders, stock := k.source("orders", ""), k.source("stock", "")
	f.read(t, reading{brokerKind: k, sources: orders, names: "orders"})
	n := f.startReader(t, b, messagingtest.NewBroker(), func(p *process) {
		delete(p.consumers, v1alpha1.UpstreamProtocolKafka)
	})
	first := b.Consumers()
	series := func(name, value string) string {
		return `ruralz_ingress_messages_total{listener="` + name + `",protocol="nats",result="done"} ` + value
	}

	f.read(t, reading{brokerKind: k, sources: orders + stock, names: "orders, stock"})
	n.eventually("the second source", func() bool { return len(b.Consumers()) == 2 })
	if second := b.Consumers(); second[0] != first[0] || !slices.Equal(second[1].Subscription.Topics, []string{"stock.>"}) {
		t.Errorf("the Node reads %q and %q, want the first source with its old consumer", second[0].Subscription.Topics, second[1].Subscription.Topics)
	}
	f.shows(t, n, series("orders", "0"), series("stock", "0"))

	f.read(t, reading{brokerKind: kafkaKind(), sources: kafkaKind().source("orders", ""), names: "orders"})
	n.eventually("the Revision to be refused", func() bool {
		return strings.Contains(n.logs.String(), "this build has no consumer for the protocol kafka") && strings.Contains(n.logs.String(), "RZ-CFG-040")
	})
	if cs := b.Consumers(); len(cs) != 2 || cs[0] != first[0] {
		t.Errorf("%d consumers are open after a Revision that was refused, want the two of before", len(cs))
	}

	f.read(t, reading{brokerKind: k, sources: stock, names: "stock"})
	n.eventually("the first source to leave", func() bool { return len(b.Consumers()) == 1 })
	b.Publish(0, k.messageOf("stock", "a pallet"))
	n.still("the message to be confirmed", func() bool { return len(b.Unconfirmed()) == 0 })
	if got := up.requests(); !slices.Equal(got, []string{k.requestOf("stock", "a pallet")}) {
		t.Errorf("the Upstream got %q, want the message once", got)
	}
	f.shows(t, n, series("stock", "1"))
	f.hides(t, n, `listener="orders"`)
	n.over(b)
}

// TestRunHandsOverEventSources checks a Zero-Downtime Upgrade
// (docs/architecture/07-multi-protocol.md "Limits of an event source"). The new process
// reads nothing until the old one has accepted it. Then both do, until the old one drains,
// so a source takes messages at any time, and every message gets its request and its
// confirmation.
func TestRunHandsOverEventSources(t *testing.T) {
	k := natsKind()
	b, up := ingresstest.NewBroker(t, k.kind, 0), newTaker(t, nil)
	f := newFixture(t, up.addr)
	f.read(t, reading{brokerKind: k, sources: k.source("orders", ", maxInFlight: 4"), names: "orders"})
	holder := f.startReader(t, b, messagingtest.NewBroker())
	succ := f.launchReader(t, b, messagingtest.NewBroker())
	succ.still("the successor to boot", func() bool { return strings.Contains(succ.logs.String(), "handover gate started") })

	var want []string
	both := false
	for deadline := time.Now().Add(realBound); !holder.ended(); {
		if time.Now().After(deadline) {
			t.Fatalf("no handover within %v\nsuccessor:\n%s\nholder:\n%s", realBound, succ.logs.String(), holder.logs.String())
		}
		if succ.ended() {
			t.Fatalf("the successor exited %d\nsuccessor:\n%s\nholder:\n%s", succ.code, succ.logs.String(), holder.logs.String())
		}
		both = both || len(b.Consumers()) == 2
		if !b.Taking() {
			t.Error("no source takes messages during the handover")
		}
		value := fmt.Sprintf("order %d", len(want))
		want = append(want, k.requestOf("orders", value))
		b.Publish(0, k.messageOf("orders", value))
		time.Sleep(5 * time.Millisecond)
		holder.clk.Advance(100 * time.Millisecond)
		succ.clk.Advance(100 * time.Millisecond)
	}
	if !both {
		t.Error("the sources of the two processes never read at the same time")
	}
	succ.still("the log of the new source", func() bool { return len(records(succ.logs.String(), "event source takes messages")) == 1 })
	accepted := strings.Index(succ.logs.String(), `"msg":"handover accepted"`)
	if reads := strings.Index(succ.logs.String(), `"msg":"event source takes messages"`); accepted < 0 || reads < accepted {
		t.Errorf("the successor read before the holder accepted it\n%s", succ.logs.String())
	}
	if holder.code != ExitOK {
		t.Errorf("the holder's Run() = %d after the handover, want %d\n%s", holder.code, ExitOK, holder.logs.String())
	}
	succ.eventually("every message to be confirmed", func() bool { return len(b.Unconfirmed()) == 0 })
	got := up.requests()
	for _, r := range want {
		if !slices.Contains(got, r) {
			t.Errorf("the Upstream never got %q", r)
		}
	}
	succ.over(b)
}

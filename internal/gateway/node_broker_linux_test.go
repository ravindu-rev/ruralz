// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// startPublisher starts a Node on f that publishes each request to the topic orders of b,
// an Upstream of protocol nats, and returns it once it is ready.
func (f fixture) startPublisher(t *testing.T, b *messagingtest.Broker) *testNode {
	t.Helper()
	writeFile(t, f.bundle, "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: "+strconv.Itoa(f.adminPort)+
		"\n  listeners:\n    - name: web\n      protocol: http\n      port: "+strconv.Itoa(f.webPort)+"\n"+
		"---\napiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata:\n  name: events\nspec:\n  protocol: nats\n  endpoints:\n    - address: \"127.0.0.1:4222\"\n"+
		"  messaging:\n    topic: orders\n"+
		"---\napiVersion: ruralz/v1beta1\nkind: Route\nmetadata:\n  name: orders\nspec:\n  match:\n    path:\n      prefix: /\n  upstreams:\n    - name: events\n")
	preview := milestone.Preview()
	n := startNode(t, f.env(nil), func(p *process) {
		p.serving = &preview
		p.brokers = map[v1alpha1.UpstreamProtocol]messaging.Open{v1alpha1.UpstreamProtocolNATS: b.Open}
	})
	n.eventually("/readyz ready", func() bool {
		code, _, _ := get(t.Context(), f.adminURL(admin.PathReadyz), false)
		return code == http.StatusOK
	})
	return n
}

// adminURL returns the URL of path on the admin port.
func (f fixture) adminURL(path string) string {
	return "http://127.0.0.1:" + strconv.Itoa(f.adminPort) + path
}

// post sends text to the Node and returns the status and the body of the answer, 0 when
// there is none.
func (f fixture) post(ctx context.Context, text string) (int, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(f.webPort)+"/orders", strings.NewReader(text))
	if err != nil {
		return 0, err.Error()
	}
	resp, err := client().Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// broker returns what /debug/upstreams tells of the Node's only Upstream.
func (f fixture) broker(t *testing.T) (adminapi.UpstreamInfo, adminapi.BrokerInfo) {
	t.Helper()
	var body adminapi.Upstreams
	_, _, text := get(t.Context(), f.adminURL(admin.PathUpstreams), true)
	if err := json.Unmarshal([]byte(text), &body); err != nil || len(body.Upstreams) != 1 || body.Upstreams[0].Broker == nil {
		t.Fatalf("/debug/upstreams = %s, want the broker of one Upstream", text)
	}
	return body.Upstreams[0], *body.Upstreams[0].Broker
}

// TestRunPublishesToMessageBrokers checks a Node end to end
// (docs/architecture/07-multi-protocol.md "Kafka, NATS JetStream and MQTT"): the client of
// the brokers connects while the Node boots, under its node.id; a request becomes a message
// and is answered with 202; a broker that goes away degrades the Node, whose log, metrics
// and /debug/upstreams say so, until it is back.
func TestRunPublishesToMessageBrokers(t *testing.T) {
	b := messagingtest.NewBroker()
	f := newFixture(t, "")
	n := f.startPublisher(t, b)
	id, _ := records(n.logs.String(), "ruralzd starting")[0]["node_id"].(string)
	if cs := b.Clients(); len(cs) != 1 || id == "" || cs[0].Producer.Node != id {
		t.Fatalf("the broker has %d clients, want one of the Node %q", len(cs), id)
	}
	if code, text := f.post(t.Context(), "an order"); code != http.StatusAccepted || text != "" {
		t.Errorf("the Node answered %d %q, want 202 without content", code, text)
	}
	if got := b.Received(); len(got) != 1 || got[0].Topic != "orders" || string(got[0].Value) != "an order" || got[0].ID == "" {
		t.Errorf("the broker has %+v, want the order", got)
	}
	// says checks the metrics, the log and /debug/upstreams once the state is logged times times.
	says := func(msg string, times int, connected bool) {
		t.Helper()
		n.eventually("the line of the log", func() bool { return len(records(n.logs.String(), msg)) == times })
		if r := records(n.logs.String(), msg)[times-1]; r["component"] != "upstream" || r["upstream"] != "events" {
			t.Errorf("the log has %v, want the component and the Upstream", r)
		}
		if _, s := f.broker(t); s.Connected != connected || (s.ErrorKind == nil) != connected || s.Unconfirmed != 0 {
			t.Errorf("/debug/upstreams has %+v, want connected %t", s, connected)
		}
		value := " 1\n"
		if connected {
			value = " 0\n"
		}
		// Scrapes share what one of them gathered, for a window of the process clock.
		n.eventually("the state in /metrics", func() bool {
			_, _, metrics := get(t.Context(), f.adminURL(admin.PathMetrics), true)
			return strings.Contains(metrics, "\n"+`ruralz_upstream_degraded_info{reason="broker_unreachable",upstream="events"}`+value) &&
				strings.Contains(metrics, "\n"+`ruralz_node_degraded_info{reason="broker_unreachable"}`+value) &&
				strings.Contains(metrics, "\n"+`ruralz_upstream_unconfirmed_messages{upstream="events"} 0`+"\n")
		})
	}
	says("message broker connected", 1, true)
	b.Stop(nil)
	says("message broker not connected", 1, false)
	b.Start()
	says("message broker connected", 2, true)
	if code := n.stop(); code != ExitOK {
		t.Errorf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
	}
	if cs := b.Clients(); len(cs) != 0 {
		t.Errorf("%d clients are open after the Node ended", len(cs))
	}
}

// TestRunDrainsMessageBrokers checks the clients of brokers at the end of a Drain
// (docs/architecture/07-multi-protocol.md "Connections to brokers"). Each closes after the
// last request, once its last message is confirmed, whose client has left here. One that
// waits for that holds the Drain up for 2 s after the deadline, as an admin request would,
// and then closes with the Node.
func TestRunDrainsMessageBrokers(t *testing.T) {
	for _, tt := range []struct {
		name      string
		confirmed bool
	}{
		{"a message that the broker confirms meanwhile", true},
		{"a message that the broker never confirms", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := messagingtest.NewBroker()
			f := newFixture(t, "")
			n := f.startPublisher(t, b)
			b.Mute(true)
			b.Keep(true)
			ctx, leave := context.WithCancel(t.Context())
			left := make(chan struct{})
			go func() {
				defer close(left)
				_, _ = f.post(ctx, "an order")
			}()
			n.still("the message at the broker", func() bool { return len(b.Received()) == 1 })
			leave()
			<-left
			n.still("the end of the request", func() bool {
				u, s := f.broker(t)
				return u.RetryBudget.Originals == 0 && s.Unconfirmed == 1
			})

			n.cancel()
			n.still("the Drain started", func() bool { return len(records(n.logs.String(), "drain started")) == 1 })
			n.clk.Advance(drain.AcceptWindow + drain.Deadline)
			n.still("the Drain deadline", func() bool { return len(records(n.logs.String(), "drain deadline reached")) == 1 })
			n.still("the end of the admin server", func() bool {
				var d net.Dialer
				c, err := d.DialContext(t.Context(), "tcp", "127.0.0.1:"+strconv.Itoa(f.adminPort))
				if err == nil {
					_ = c.Close()
				}
				return err != nil
			})
			n.still("the client to take no more messages", func() bool { return len(b.Clients()) == 0 })
			if n.ended() {
				t.Fatalf("the Node ended before its message was confirmed\n%s", n.logs.String())
			}
			if tt.confirmed {
				b.Mute(false)
			} else {
				n.clk.Advance(drain.EndBound)
			}
			select {
			case <-n.exited:
			case <-time.After(realBound):
				t.Fatalf("the Node still runs\n%s", n.logs.String())
			}
			if n.code != ExitOK {
				t.Errorf("Run() = %d, want %d\n%s", n.code, ExitOK, n.logs.String())
			}
			var failed []any
			for _, r := range records(n.logs.String(), "drain step failed") {
				failed = append(failed, r["step"])
			}
			if want := !tt.confirmed; (len(failed) == 1 && failed[0] == "message brokers") != want || len(failed) > 1 {
				t.Errorf("the Drain failed to end %v, want the clients of brokers among them: %t", failed, want)
			}
		})
	}
}

// ended reports whether Run has returned.
func (n *testNode) ended() bool {
	select {
	case <-n.exited:
		return true
	default:
		return false
	}
}

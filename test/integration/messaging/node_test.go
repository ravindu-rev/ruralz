// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockup"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// Times of the Nodes, on the clock that the tests move.
const (
	// stride is how far walk moves it at a time.
	stride = 250 * time.Millisecond
	// connectTimeout is that of the broker Upstream.
	connectTimeout = 5 * time.Second
	// unhurried is a timeout of the broker Upstream that no walk reaches, and the
	// Routes have a longer one than any.
	unhurried    = 30 * time.Minute
	routeTimeout = time.Hour
)

// The secrets of the Nodes, as the harness knows them (topology.NodeOptions.Secrets).
const (
	caRef       = "file:/etc/ruralz/brokers/ca.pem"
	passwordRef = "file:/etc/ruralz/brokers/password" //nolint:gosec // G101: where the password is, not the password
)

// rig is Nodes in front of a broker. The Upstream events of each has it as its only
// Endpoint, and the path /events/<topic> publishes to the topic.
type rig struct {
	t      *testing.T
	b      *broker
	top    *topology.Topology
	up     *mockup.Server
	nodes  []*topology.Node
	client *http.Client
}

// options are what a rig has in another way than most.
type options struct {
	// nodes is how many there are, one for 0.
	nodes int
	// timeout is that of the broker Upstream, unhurried for 0.
	timeout time.Duration
	// once has the Nodes try each message once.
	once bool
	// most is messaging.maxValueBytes, 1Ki for "".
	most string
}

// newRig starts Nodes with a password that the broker takes from now on, and has the
// proxy pass everything on again once t ends.
func newRig(t *testing.T, b *broker, o options) *rig {
	t.Helper()
	p := ruralzd(t)
	t.Cleanup(func() {
		b.deaf.Store(false)
		b.mode(t, faultproxy.Pass{})
	})
	r := &rig{t: t, b: b, top: topology.New(t, topology.Config{Binary: p.Ruralzd, TestClock: true, Digest: p.digest})}
	var err error
	if r.up, err = r.top.StartMockUpstream(mockup.Config{Name: "backend"}); err != nil {
		t.Fatal(err)
	}
	password := r.top.Canary()
	b.password(t, password)
	r.nodes, err = r.top.AddNodes(t.Context(), max(o.nodes, 1), topology.NodeOptions{
		Bundle:  r.bundle(o),
		Secrets: map[string][]byte{caRef: r.top.WithCanary(b.ca.CertPEM), passwordRef: []byte(password + "\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.client = r.top.HTTPClient()
	return r
}

// bundle returns the Bundle of the Nodes.
func (r *rig) bundle(o options) []byte {
	var key, mechanism, retries string
	b, most := r.b, cmp.Or(o.most, "1Ki")
	if b.protocol == "kafka" {
		key = "\n    key: '\"x-key\" in request.headers ? request.headers[\"x-key\"] : \"\"'"
	}
	if b.mechanism != "" {
		mechanism = "\n        mechanism: " + b.mechanism
	}
	if o.once {
		retries = "\n  retries: {attempts: 0}"
	}
	timeout := cmp.Or(o.timeout, unhurried)
	_, ca, _ := strings.Cut(caRef, ":")
	_, password, _ := strings.Cut(passwordRef, ":")
	return fmt.Appendf(nil, `apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: backend
spec:
  protocol: http
  endpoints:
    - address: %q
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: backend
spec:
  match:
    path: {prefix: /}
  upstreams:
    - name: backend
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: events
spec:
  protocol: %s
  endpoints:
    - address: %q
  tls:
    caCertificate: {secretRef: {provider: file, name: %s}}
  connectTimeout: %s
  timeout: %s%s
  messaging:
    topicExpression: request.pathParams.topic%s
    headers:
      content-type: '"application/json"'
      tenant: '"x-tenant" in request.headers ? request.headers["x-tenant"] : ""'
    messageId: '"idempotency-key" in request.headers ? request.headers["idempotency-key"] : ""'
    maxValueBytes: %s
    credentials:
      basic:
        username: %s
        password: {secretRef: {provider: file, name: %s}}%s
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: events
spec:
  match:
    path: {template: "/events/{topic}"}
    methods: [POST]
  upstreams:
    - name: events
  timeout: %s
`, r.up.Addr(), b.protocol, b.front.Addr(), ca, connectTimeout, timeout, retries, key, most, nodeUser, password, mechanism, routeTimeout)
}

// answer is what a client got.
type answer struct {
	status int
	body   string
	// code is that of a problem document.
	code string
	err  error
}

// post sends body as an event for topic to the Node with that number, with the fields
// of header by turns their names and values.
func (r *rig) post(node int, topic, body string, header ...string) <-chan answer {
	r.t.Helper()
	return r.send(node, http.MethodPost, "/events/"+topic, body, header...)
}

func (r *rig) send(node int, method, path, body string, header ...string) <-chan answer {
	r.t.Helper()
	req, err := http.NewRequestWithContext(r.t.Context(), method, r.nodes[node].URL("web")+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	got := make(chan answer, 1)
	go func() { got <- r.do(req) }()
	return got
}

func (r *rig) do(req *http.Request) answer {
	resp, err := r.client.Do(req)
	if err != nil {
		return answer{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	a := answer{status: resp.StatusCode, body: string(b), err: err}
	if resp.Header.Get("Content-Type") == problem.ContentType {
		if d, err := problem.Decode(b); err == nil {
			a.code = d.Code
		}
	}
	return a
}

// still returns the answer to a request while the clock of the Nodes stands still.
func (r *rig) still(got <-chan answer) answer {
	r.t.Helper()
	select {
	case a := <-got:
		return a
	case <-time.After(patience):
		r.t.Fatalf("no answer within %v while the clock of the Node stands still", patience)
		return answer{}
	}
}

// walk returns the answer to a request while the clock of the Nodes goes on.
func (r *rig) walk(got <-chan answer) answer {
	r.t.Helper()
	return comes(r, "the answer", got)
}

// comes returns what c gives while the clock of the Nodes goes on, or its zero value
// once c is closed.
func comes[T any](r *rig, what string, c <-chan T) (v T) {
	r.t.Helper()
	r.pass(what, func() bool {
		select {
		case v = <-c:
			return true
		default:
			return false
		}
	})
	return v
}

// pass moves the clock of the Nodes on until ok holds.
func (r *rig) pass(what string, ok func() bool) {
	r.t.Helper()
	until(r.t, what, func() bool {
		if ok() {
			return true
		}
		r.advance(stride)
		return false
	})
}

func (r *rig) advance(d time.Duration) {
	r.t.Helper()
	if err := r.top.Advance(r.t.Context(), d); err != nil {
		r.t.Fatalf("advance the clock of the Nodes by %v: %v", d, err)
	}
}

// published moves the clock of the Nodes on until an event for topic is published, and
// returns what else came to the topic before it.
func (r *rig) published(topic string, got <-chan message) (others []message) {
	r.t.Helper()
	body := "an event of " + r.top.Now().String()
	until(r.t, "an event that is published", func() bool {
		return r.walk(r.post(0, topic, body)).status == http.StatusAccepted
	})
	for {
		m := receive(r.t, got)
		if m.value == body {
			return others
		}
		others = append(others, m)
	}
}

// expect reports an answer with another status or code.
func (r *rig) expect(what string, a answer, status int, code string) {
	r.t.Helper()
	if a.err != nil || a.status != status || a.code != code {
		r.t.Errorf("%s: the Node answered %d %s %s (%v), want %d %s", what, a.status, a.code, a.body, a.err, status, code)
	}
}

// broker returns what the first Node says about its connection to the broker.
func (r *rig) broker() adminapi.BrokerInfo {
	r.t.Helper()
	resp, err := r.nodes[0].Admin(r.t.Context(), "/debug/upstreams")
	if err != nil {
		r.t.Fatal(err)
	}
	var doc adminapi.Upstreams
	if err := json.Unmarshal(resp.Body, &doc); err != nil {
		r.t.Fatalf("/debug/upstreams %q: %v", resp.Body, err)
	}
	for _, u := range doc.Upstreams {
		if u.Broker != nil {
			return *u.Broker
		}
	}
	r.t.Fatalf("/debug/upstreams has no broker: %s", resp.Body)
	return adminapi.BrokerInfo{}
}

// metric returns the value of a metric of the first Node, which collects its metrics
// once a second.
func (r *rig) metric(name string, labels ...string) float64 {
	r.t.Helper()
	r.advance(time.Second)
	resp, err := r.nodes[0].AdminAs(r.t.Context(), "/metrics", topology.Metrics)
	if err != nil {
		r.t.Fatal(err)
	}
	set, err := promtext.ParseBytes(resp.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	v, err := set.Value(name, promtext.L(labels...))
	if err != nil {
		r.t.Fatal(err)
	}
	return v
}

// logged returns how many lines of the logs of the Nodes have msg.
func (r *rig) logged(msg string) int {
	r.t.Helper()
	all := 0
	for _, n := range r.nodes {
		files, err := filepath.Glob(filepath.Join(n.LogDir(), "*.out"))
		if err != nil {
			r.t.Fatal(err)
		}
		for _, f := range files {
			text, err := os.ReadFile(f) //nolint:gosec // G304: a log that the harness has the Node write.
			if err != nil {
				r.t.Fatal(err)
			}
			all += strings.Count(string(text), fmt.Sprintf("%q:%q", "msg", msg))
		}
	}
	return all
}

// ended moves the clock of the Nodes on until p has ended, and reports an exit code
// other than 0.
func (r *rig) ended(p *proc.Process) {
	r.t.Helper()
	comes(r, "the end of "+p.Name(), p.Done())
	if code, err := p.Wait(r.t.Context()); code != 0 || err != nil {
		r.t.Errorf("%s ended with %d (%v), want 0", p.Name(), code, err)
	}
}

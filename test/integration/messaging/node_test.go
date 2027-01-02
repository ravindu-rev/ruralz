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
	"slices"
	"strings"
	"syscall"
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
	// otherRef is for a second broker, since a secret goes to one destination alone.
	otherRef = "file:/etc/ruralz/brokers/other"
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
	// secrets are those of the Nodes, and login is the one with the password for the broker,
	// passwordRef for "".
	secrets map[string][]byte
	login   string
	// key is that of the device deviceName.
	key string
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
	// own has a message take its topic, key, header tenant and ID from the JSON of its
	// own value. One that is no JSON has the topic of its path and none of the others.
	own bool
	// devices has the Nodes take messages of devices for the same Upstream, on the
	// topic events/<topic>.
	devices bool
}

// newRig starts Nodes that publish to b.
func newRig(t *testing.T, b *broker, o options) *rig {
	t.Helper()
	r := meet(t, b)
	r.serve(max(o.nodes, 1), r.bundle(o))
	return r
}

// meet returns a rig without Nodes, whose password the broker takes from now on, and has
// the proxy pass everything on again once t ends.
func meet(t *testing.T, b *broker) *rig {
	t.Helper()
	t.Cleanup(func() {
		b.deaf.Store(false)
		b.mode(t, faultproxy.Pass{})
	})
	r := alone(t)
	r.b = b
	var err error
	if r.up, err = r.top.StartMockUpstream(mockup.Config{Name: "backend"}); err != nil {
		t.Fatal(err)
	}
	password := r.top.Canary()
	r.secrets = map[string][]byte{caRef: r.top.WithCanary(b.ca.CertPEM), passwordRef: []byte(password + "\n")}
	b.password(t, password)
	return r
}

// alone returns a rig without Nodes and without a broker.
func alone(t *testing.T) *rig {
	t.Helper()
	p := ruralzd(t)
	top := topology.New(t, topology.Config{Binary: p.Ruralzd, TestClock: true, Digest: p.digest})
	return &rig{t: t, top: top, client: top.HTTPClient(), key: top.Canary()}
}

// serve starts n Nodes that serve bundle, with env in their environment.
func (r *rig) serve(n int, bundle []byte, env ...string) {
	r.t.Helper()
	var err error
	r.nodes, err = r.top.AddNodes(r.t.Context(), n, topology.NodeOptions{Bundle: bundle, Env: env, Secrets: r.secrets})
	if err != nil {
		r.t.Fatal(err)
	}
}

// reload has every Node serve bundle.
func (r *rig) reload(bundle []byte) {
	r.t.Helper()
	for _, n := range r.nodes {
		next, err := n.Reload(r.t.Context(), bundle)
		if err != nil {
			r.t.Fatal(err)
		}
		if err := n.Signal(r.t.Context(), syscall.SIGHUP); err != nil {
			r.t.Fatal(err)
		}
		if err := n.WaitRevision(r.t.Context(), next.TestDigest); err != nil {
			r.t.Fatal(err)
		}
	}
}

// renew gives the first Node another password for the broker, which does not know it yet.
func (r *rig) renew() (password string) {
	r.t.Helper()
	password = r.top.Canary()
	r.rewrite(passwordRef, []byte(password+"\n"))
	return password
}

// rewrite gives the secret ref of the first Node another value.
func (r *rig) rewrite(ref string, value []byte) {
	r.t.Helper()
	path, ok := r.nodes[0].SecretPath(ref)
	if !ok {
		r.t.Fatalf("the Node has no file for %s", ref)
	}
	if err := os.WriteFile(path+".new", value, 0o600); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		r.t.Fatal(err)
	}
}

// takeover starts another process for the first Node, as a Zero-Downtime Upgrade does. It
// returns the old one, and what gets a value once the other one has taken over.
func (r *rig) takeover() (old *proc.Process, over <-chan error) {
	r.t.Helper()
	n := r.nodes[0]
	old = n.Process()
	successor, err := n.Handover(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	holds := make(chan error, 1)
	go func() { holds <- n.WaitHolder(r.t.Context(), successor) }()
	return old, holds
}

// upstream returns the Upstream name of the broker, with more in its spec and options in
// its messaging, each a line of YAML or none.
func (r *rig) upstream(name string, more, options []string) string {
	_, ca, _ := strings.Cut(caRef, ":")
	_, password, _ := strings.Cut(cmp.Or(r.login, passwordRef), ":")
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, `---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: %s
spec:
  protocol: %s
  endpoints:
    - address: %q
  tls:
    caCertificate: {secretRef: {provider: file, name: %s}}
  connectTimeout: %s
`, name, r.b.protocol, r.b.front.Addr(), ca, connectTimeout)
	for _, line := range more {
		_, _ = fmt.Fprintf(&b, "  %s\n", line)
	}
	_, _ = fmt.Fprintf(&b, `  messaging:
    credentials:
      basic:
        username: %s
        password: {secretRef: {provider: file, name: %s}}
`, nodeUser, password)
	if r.b.mechanism != "" {
		_, _ = fmt.Fprintf(&b, "        mechanism: %s\n", r.b.mechanism)
	}
	for _, line := range options {
		_, _ = fmt.Fprintf(&b, "    %s\n", line)
	}
	return b.String()
}

// bundle returns the Bundle of the Nodes.
func (r *rig) bundle(o options) []byte {
	more := []string{fmt.Sprintf("timeout: %s", cmp.Or(o.timeout, unhurried))}
	if o.once {
		more = append(more, "retries: {attempts: 0}")
	}
	messaging := []string{
		"topicExpression: request.pathParams.topic",
		"headers:",
		"  content-type: '\"application/json\"'",
		"  tenant: '\"x-tenant\" in request.headers ? request.headers[\"x-tenant\"] : \"\"'",
		"messageId: '\"idempotency-key\" in request.headers ? request.headers[\"idempotency-key\"] : \"\"'",
		"maxValueBytes: " + cmp.Or(o.most, "1Ki"),
	}
	key := `"x-key" in request.headers ? request.headers["x-key"] : ""`
	if o.own {
		messaging = []string{
			"topicExpression: 'request.body == null ? request.pathParams.topic : string(request.body.topic)'",
			"headers: {tenant: 'request.body == null ? \"\" : string(request.body.tenant)'}",
			"messageId: 'request.body == null ? \"\" : \"order-\" + string(request.body.orderId)'",
		}
		key = `request.body == null ? "" : string(request.body.orderId)`
	}
	if r.b.protocol == "kafka" {
		messaging = append(messaging, fmt.Sprintf("key: '%s'", key))
	}
	listener, resources := "", ""
	if o.devices {
		listener, resources = deviceListener, r.devices()+fmt.Sprintf(`---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: devices
spec:
  match: {topic: "events/{topic}"}
  upstreams:
    - name: events
  timeout: %s
`, routeTimeout)
	}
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
%s---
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
%s---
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
%s`, listener, r.up.Addr(), r.upstream("events", more, messaging), routeTimeout, resources)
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

// metric returns the value of a metric of the first Node.
func (r *rig) metric(name string, labels ...string) float64 {
	r.t.Helper()
	return r.metricOf(0, name, labels...)
}

// metricOf returns the value of a metric of the Node with that number.
func (r *rig) metricOf(node int, name string, labels ...string) float64 {
	r.t.Helper()
	v, err := r.metrics(node).Value(name, promtext.L(labels...))
	if err != nil {
		r.t.Fatal(err)
	}
	return v
}

// metrics returns those of the Node with that number, which collects them once a second.
func (r *rig) metrics(node int) promtext.Set {
	r.t.Helper()
	r.advance(time.Second)
	resp, err := r.nodes[node].AdminAs(r.t.Context(), "/metrics", topology.Metrics)
	if err != nil {
		r.t.Fatal(err)
	}
	set, err := promtext.ParseBytes(resp.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	return set
}

// ready reports a first Node that takes no requests.
func (r *rig) ready(when string) {
	r.t.Helper()
	if doc, status, err := r.nodes[0].Readyz(r.t.Context()); err != nil || status != http.StatusOK {
		r.t.Errorf("/readyz = %d %+v (%v) %s", status, doc, err, when)
	}
}

// drains has the first Node end, and returns once it says so.
func (r *rig) drains() {
	r.t.Helper()
	n := r.nodes[0]
	if err := n.Signal(r.t.Context(), syscall.SIGTERM); err != nil {
		r.t.Fatal(err)
	}
	until(r.t, "the Drain", func() bool {
		doc, status, err := n.Readyz(r.t.Context())
		return err == nil && status == http.StatusServiceUnavailable && slices.ContainsFunc(doc.Reasons, func(why adminapi.ReadyReason) bool {
			return why.Reason == adminapi.ReasonDraining
		})
	})
}

// logged returns how many lines of the logs of the Nodes have msg.
func (r *rig) logged(msg string) int {
	r.t.Helper()
	return len(r.records(msg))
}

// records returns the lines of the logs of the Nodes that have msg.
func (r *rig) records(msg string) (all []map[string]any) {
	r.t.Helper()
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
			for line := range strings.Lines(string(text)) {
				if !strings.Contains(line, fmt.Sprintf("%q:%q", "msg", msg)) {
					continue
				}
				var one map[string]any
				if err := json.Unmarshal([]byte(line), &one); err != nil {
					r.t.Fatalf("the log has %q: %v", line, err)
				}
				all = append(all, one)
			}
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

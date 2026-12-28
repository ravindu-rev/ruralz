// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// limits.maxBufferedBytes is one budget for whatever the Node builds from bodies
// (docs/architecture/02-configuration-model.md "Body buffering and limits"), however
// many clients at once send bodies that take many times their own length once they are
// decoded: the live heap stays below it but for what a request takes without a body,
// and the Node serves on.

const (
	// crowdBuffers is limits.maxBufferedBytes of the Node.
	crowdBuffers = 16 << 20
	// crowdBody is the longest body that the Node takes.
	crowdBody = 128 << 10
	// crowdRequest is what one request takes beside the budget: its fields, its answer, its
	// record, and what the pools have ready for it.
	crowdRequest = 12 << 10
)

// crowdBundle is a Node with little memory for bodies, and one Route for each kind of
// Policy that reads or writes a whole body.
func crowdBundle() string {
	var b strings.Builder
	b.WriteString(`apiVersion: ruralz/v1alpha1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http
      port: 8080
  limits:
    maxRequestBodyBytes: ` + strconv.Itoa(crowdBody) + `
    maxResponseBodyBytes: ` + strconv.Itoa(crowdBody) + `
    maxBufferedBytes: ` + strconv.Itoa(crowdBuffers) + `
  telemetry:
    traceSampling: 0
---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: orders
spec:
  protocol: http
  endpoints:
    - address: "10.0.0.1:8080"
  loadBalancing: {algorithm: round-robin}
`)
	policies := crowdPolicies()
	for _, name := range slices.Sorted(maps.Keys(policies)) {
		b.WriteString(`---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata:
  name: ` + name + `
spec:
` + policies[name] + `---
apiVersion: ruralz/v1alpha1
kind: Route
metadata:
  name: ` + name + `
spec:
  match:
    path: {prefix: /` + name + `}
    methods: [POST]
  policies:
    - name: ` + name + `
  upstreams:
    - name: orders
  timeout: 5s
`)
	}
	return b.String()
}

// crowdPolicies are the Policies by name, which is that of their Route as well.
func crowdPolicies() map[string]string {
	return map[string]string{
		"schema": `  type: validation.json-schema
  config:
    schema: {type: object}
`,
		"cel": `  type: authz.cel
  config:
    rule: "size(request.body) >= 0"
`,
		"opa": `  type: authz.opa
  config:
    query: data.ruralz.allow
    module: |
      package ruralz

      default allow := false

      allow if is_object(input.request.body)
`,
		"cedar": `  type: authz.cedar
  config:
    policies: |
      permit (principal, action, resource) when { context.request.body != {} };
`,
		"transform": `  type: transform.request
  config:
    set:
      - {target: body, name: seen, valueExpression: "size(request.body)"}
`,
		"answer": `  type: transform.response
  config:
    set:
      - {target: body, name: seen, valueExpression: "size(response.body)"}
`,
	}
}

// crowdBodies are JSON objects that take many times their own length once they are
// decoded: as long as the Node takes them, which is too much decoded, and a sixth of it.
func crowdBodies() map[string][]byte {
	all := map[string][]byte{}
	for name, size := range map[string]int{"-long": crowdBody, "-short": crowdBody / 6} {
		list := func(item string) []byte {
			n := (size - len(`{"a":[`) - len(`]}`) + 1) / (len(item) + 1)
			return []byte(`{"a":[` + strings.Repeat(item+",", n-1) + item + `]}`)
		}
		var flat bytes.Buffer
		flat.WriteString(`{"":1`)
		for i := 0; flat.Len() < size-16; i++ {
			flat.WriteString(`,"` + strconv.FormatInt(int64(i), 36) + `":1`)
		}
		flat.WriteByte('}')
		all["members"+name] = flat.Bytes()
		all["objects"+name] = list(`{"a":1}`)
		all["digits"+name] = list(`1`)
		all["nested"+name] = list(strings.Repeat(`{"":`, 30) + `1` + strings.Repeat(`}`, 30))
	}
	return all
}

// crowdUpstream is the transport of the Upstream orders: it reads a request to its
// end, and answers one to /answer/<body> with that body.
type crowdUpstream struct{ bodies map[string][]byte }

func (u crowdUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
		_ = r.Body.Close()
	}
	name, _ := strings.CutPrefix(r.URL.Path, "/answer/")
	b := []byte("{}")
	if large, ok := u.bodies[name]; ok {
		b = large
	}
	return &http.Response{
		Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}, "Content-Length": {strconv.Itoa(len(b))}},
		Body:   io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b)), Request: r,
	}, nil
}

// turns has goroutines run one at a time, each until it passes its turn on to the next:
// all of them are at work at once, always in the same order, and rest while the one
// whose turn it is measures the heap.
type turns struct {
	// at is whose turn it is. wake has what each goroutine waits for, nil where it has
	// ended. Only the goroutine whose turn it is uses them.
	at   int
	wake []chan struct{}
}

// run has n goroutines run f, and returns when all have ended.
func (t *turns) run(n int, f func(i int)) {
	t.at, t.wake = 0, make([]chan struct{}, n)
	for i := range t.wake {
		t.wake[i] = make(chan struct{})
	}
	over := make(chan struct{})
	for i, turn := range t.wake {
		go func() {
			<-turn
			f(i)
			t.wake[i] = nil
			if !t.next() {
				close(over)
				return
			}
			t.wake[t.at] <- struct{}{}
		}()
	}
	t.wake[0] <- struct{}{}
	<-over
	t.wake = nil
}

// next gives the turn to the next goroutine that has not ended, and reports whether
// there is one.
func (t *turns) next() bool {
	for range t.wake {
		if t.at = (t.at + 1) % len(t.wake); t.wake[t.at] != nil {
			return true
		}
	}
	return false
}

// pass lets the others have a turn each. It does nothing outside of run.
func (t *turns) pass() {
	me := t.at
	if t.next() && t.at != me {
		turn := t.wake[me]
		t.wake[t.at] <- struct{}{}
		<-turn
	}
}

// crowdGauge is the gauge of the Node's budget. A request that has reserved memory lets
// the others go on before it takes it.
type crowdGauge struct {
	allocs.Gauge[emit.Stripe]
	turns turns
}

func (g *crowdGauge) Add(s emit.Stripe, n int64) {
	g.Gauge.Add(s, n)
	if n > 0 {
		g.turns.pass()
	}
}

// crowdReader is a body that arrives in pieces, those of the other requests in between.
type crowdReader struct {
	left  []byte
	turns *turns
}

func (r *crowdReader) Read(p []byte) (int, error) {
	r.turns.pass()
	if len(r.left) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.left[:min(len(r.left), 16<<10)])
	r.left = r.left[n:]
	return n, nil
}

func (*crowdReader) Close() error { return nil }

// TestManyLargeBodies checks the peak of a crowd of requests, and that the Node serves on.
func TestManyLargeBodies(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what the heap holds")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	bodies := crowdBodies()
	g := &crowdGauge{}
	budget := body.NewBudget(crowdBuffers, g)
	h := newNode(t, nodeParts{
		bundle: crowdBundle(), clock: clocktest.New(epoch()), stdout: io.Discard, upstream: crowdUpstream{bodies: bodies}, buffers: budget,
	})
	send := func(path string, b []byte) int {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, &crowdReader{left: b, turns: &g.turns})
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	routes := slices.Sorted(maps.Keys(crowdPolicies()))
	serves := func(when string) {
		for _, route := range routes {
			if got := send("/"+route, []byte(`{"id":7}`)); got != http.StatusOK {
				t.Errorf("%s, a small body to /%s is answered %d, want 200", when, route, got)
			}
		}
		if n := budget.Used(); n != 0 {
			t.Errorf("%s, %d bytes are still reserved", when, n)
		}
	}
	serves("before")

	type request struct {
		path string
		body []byte
	}
	var crowd []request
	for _, route := range routes {
		for _, name := range slices.Sorted(maps.Keys(bodies)) {
			b := bodies[name]
			if route == "answer" {
				b = []byte("{}")
			}
			crowd = append(crowd, request{path: "/" + route + "/" + name, body: b})
		}
	}
	codes := make([]int, len(crowd))
	g.Watch()
	idle := allocs.InUse()
	g.turns.run(len(crowd), func(i int) { codes[i] = send(crowd[i].path, crowd[i].body) })
	left := allocs.InUse() - idle

	answers := map[int]int{}
	for _, code := range codes {
		answers[code]++
	}
	t.Logf("%d requests: %v; at most %d bytes reserved, %d bytes of heap beside them, %d bytes left", len(crowd), answers, g.Peak, g.Heap.Over, left)
	if g.Peak > crowdBuffers {
		t.Errorf("%d bytes were reserved at once, more than limits.maxBufferedBytes", g.Peak)
	}
	if g.Peak < crowdBuffers/2 {
		t.Errorf("no more than %d bytes were reserved at once: the bodies are no load", g.Peak)
	}
	if most := int64(len(crowd) * crowdRequest); g.Heap.Over > most {
		t.Errorf("the heap was %d bytes above what was reserved, want at most %d for %d requests", g.Heap.Over, most, len(crowd))
	}
	for i, code := range codes {
		long := strings.HasSuffix(crowd[i].path, "-long")
		switch {
		case code == http.StatusServiceUnavailable, code == http.StatusOK && !long:
		case code == http.StatusRequestEntityTooLarge && long && !strings.HasPrefix(crowd[i].path, "/answer"):
		case code == http.StatusBadGateway && long && strings.HasPrefix(crowd[i].path, "/answer"):
		default:
			t.Errorf("%s is answered %d", crowd[i].path, code)
		}
	}
	if len(answers) < 3 {
		t.Errorf("the answers are %v: want bodies that pass, others over the limit, and requests without room", answers)
	}
	serves("afterwards")
}

// longest returns a JSON object with a list of items that is as long as one may be where
// share of four times raw is all that its values may cost.
func longest(tb testing.TB, item string, raw int, share float64) []byte {
	tb.Helper()
	list := func(n int) []byte { return []byte(`{"a":[` + strings.Repeat(item+",", n) + item + `]}`) }
	sample := list(1000)
	_, cost, err := jsonval.Decode(sample, jsonval.Options{MapObjects: true})
	if err != nil {
		tb.Fatal(err)
	}
	n := min(float64(raw), share*float64(filter.DecodedLimitFactor*raw)*float64(len(sample))/float64(cost))
	return list(int(n)/(len(item)+1) - 2)
}

// TestOneLargeBody checks the most that a Node without other requests reserves for one
// body that passes its limits, its text included: 18 times limits.maxRequestBodyBytes
// while a Policy reads its values, and 35 times while OPA or Cedar make values of their
// own of them. The bodies are those that take the most memory.
func TestOneLargeBody(t *testing.T) {
	const raw, total = 1 << 20, 512 << 20
	g := &allocs.Gauge[emit.Stripe]{}
	h := newNode(t, nodeParts{
		bundle: strings.NewReplacer(strconv.Itoa(crowdBody), strconv.Itoa(raw), strconv.Itoa(crowdBuffers), strconv.Itoa(total)).Replace(crowdBundle()),
		clock:  clocktest.New(epoch()), stdout: io.Discard, upstream: crowdUpstream{}, buffers: body.NewBudget(total, g),
	})
	for _, tt := range []struct {
		// routes are those of the Policies, with the share of the cost that the values
		// of a body have there. JSON Schema counts more for each than they cost.
		routes map[string]float64
		most   float64
	}{
		{map[string]float64{"cel": 1, "transform": 1, "schema": 0.7}, 18},
		{map[string]float64{"opa": 1, "cedar": 1}, 35},
	} {
		most := 0.0
		for route, share := range tt.routes {
			for _, item := range []string{
				`{"a":1}`, strings.Repeat("[", 60) + strings.Repeat("]", 60),
				strings.Repeat(`{"":`, 60) + "1" + strings.Repeat("}", 60), strings.Repeat(`{"a":`, 60) + "1" + strings.Repeat("}", 60),
			} {
				b := longest(t, item, raw, share)
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/"+route, bytes.NewReader(b))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				g.Peak = 0
				if h.ServeHTTP(w, r); w.Code != http.StatusOK {
					t.Errorf("/%s answers %d to %d bytes of %.10s", route, w.Code, len(b), item)
				}
				most = max(most, float64(g.Peak)/raw)
			}
		}
		if most > tt.most || most < 0.9*tt.most {
			t.Errorf("a body takes %.2f times its limit, want %v at most and about as much", most, tt.most)
		}
	}
}

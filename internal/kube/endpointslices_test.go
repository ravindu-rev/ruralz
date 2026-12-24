// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ordersSlices is where the fake API server serves the EndpointSlices of
// namespace shop.
const ordersSlices = "/apis/discovery.k8s.io/v1/namespaces/shop/endpointslices"

// object is a JSON object of a test.
type object = map[string]any

// sliceJSON returns an EndpointSlice of IPv4 addresses with fields over it.
func sliceJSON(name, rv string, fields object) string {
	s := object{
		"kind": "EndpointSlice", "apiVersion": "discovery.k8s.io/v1",
		"metadata": object{
			"name": name, "namespace": "shop", "resourceVersion": rv,
			"labels": object{"kubernetes.io/service-name": "orders"},
		},
		"addressType": "IPv4",
		"ports":       []object{{"name": "http", "port": 8080}},
		"endpoints":   []object{},
	}
	for k, v := range fields {
		s[k] = v
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// sliceList returns a list of EndpointSlices at rv; next is its continue
// token.
func sliceList(rv, next string, items ...string) string {
	return `{"kind":"EndpointSliceList","apiVersion":"discovery.k8s.io/v1","metadata":{"resourceVersion":"` + rv +
		`","continue":"` + next + `"},"items":[` + strings.Join(items, ",") + `]}`
}

// bookmark returns a bookmark event at rv.
func bookmark(rv string) string {
	return event("BOOKMARK", `{"kind":"EndpointSlice","apiVersion":"discovery.k8s.io/v1","metadata":{"resourceVersion":"`+rv+`"},"endpoints":null,"ports":null,"addressType":""}`)
}

// many returns n Endpoints without a target.
func many(n int) []object {
	out := make([]object, n)
	for i := range out {
		out[i] = object{"addresses": []string{netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}).String()}}
	}
	return out
}

func (c *cluster) endpointSlices(t *testing.T) *EndpointSlices {
	t.Helper()
	c.api.collections[ordersSlices] = true
	client, err := NewInCluster(c.options())
	if err != nil {
		t.Fatal(err)
	}
	e, err := client.EndpointSlices()
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestEndpointSlicesListConverts(t *testing.T) {
	// A list selects the Service's EndpointSlices by their label, from the
	// watch cache, in protobuf when the API server can, and keeps of each
	// what discovery uses: TCP ports, first addresses, conditions with
	// their defaults, targets.
	c := newCluster(t)
	e := c.endpointSlices(t)
	if e.Namespace() != "edge" {
		t.Errorf("Namespace = %q, want the Pod's, edge", e.Namespace())
	}
	pod := func(uid, name string) object {
		return object{"kind": "Pod", "namespace": "shop", "name": name, "uid": uid}
	}
	c.api.lists <- listScript{body: sliceList("41", "",
		sliceJSON("orders-v6", "12", object{
			"addressType": "IPv6",
			"ports":       []object{{"name": "http", "port": 8080, "protocol": "TCP"}, {"name": "dns", "port": 53, "protocol": "UDP"}, {"port": 9090}, {"name": "any"}, {"name": "bad", "port": 70000}},
			"endpoints": []object{
				{"addresses": []string{"fd00::1", "fd00::2"}, "targetRef": pod("u-1", "orders-1")},
				{"addresses": []string{"::ffff:10.0.0.9"}, "targetRef": pod("", "orders-9")},
			},
		}),
		sliceJSON("orders-a", "11", object{"endpoints": []object{
			{"addresses": []string{"10.0.0.1"}, "conditions": object{"ready": true, "serving": true, "terminating": false}},
			{"addresses": []string{"10.0.0.2"}, "conditions": object{"ready": false}},
			{"addresses": []string{"10.0.0.3"}, "conditions": object{"ready": false, "serving": true, "terminating": true}},
			{"addresses": []string{"10.0.0.4"}, "conditions": object{"ready": true, "serving": false}},
			{"addresses": []string{"not-an-ip"}},
			{"addresses": []string{}},
		}}),
		sliceJSON("orders-names", "13", object{"addressType": "FQDN", "endpoints": []object{{"addresses": []string{"a.example.com"}}}}),
	)}
	got, state, more, err := e.List(t.Context(), "shop", "orders")
	if err != nil {
		t.Fatal(err)
	}
	addr := netip.MustParseAddr
	http8080 := []SlicePort{{Name: "http", Port: 8080}}
	want := []EndpointSlice{
		{Name: "orders-a", Ports: http8080, Endpoints: []SliceEndpoint{
			{Addr: addr("10.0.0.1"), Serving: true},
			{Addr: addr("10.0.0.2")},
			{Addr: addr("10.0.0.3"), Serving: true, Terminating: true},
			{Addr: addr("10.0.0.4")},
		}},
		{Name: "orders-names", Ports: http8080},
		{Name: "orders-v6", Ports: []SlicePort{{Name: "http", Port: 8080}, {Port: 9090}, {Name: "any"}}, Endpoints: []SliceEndpoint{
			{Addr: addr("fd00::1"), Target: "u-1", Serving: true},
			{Addr: addr("10.0.0.9"), Target: "Pod/shop/orders-9", Serving: true},
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %+v\nwant %+v", got, want)
	}
	if state != "41" || more {
		t.Errorf("state %q, more %v; want the list's 41 and all of it", state, more)
	}
	r := c.api.requests()[0]
	if r.path != ordersSlices || r.query.Get("labelSelector") != "kubernetes.io/service-name=orders" ||
		r.query.Get("resourceVersion") != "0" || r.query.Get("limit") != "500" || r.query.Get("watch") != "" {
		t.Errorf("list request %s %v", r.path, r.query)
	}
	if r.auth != "Bearer sa-token" || r.agent != "ruralzd" || !strings.HasPrefix(r.accept, "application/vnd.kubernetes.protobuf,") || !strings.Contains(r.accept, "application/json") {
		t.Errorf("list headers %+v", r)
	}
}

func TestEndpointSlicesListReadsPages(t *testing.T) {
	// The pages of a list are joined; one over the body cap is asked for
	// again from the latest state with half as many objects, as the watch
	// cache ignores the limit.
	c := newCluster(t)
	e := c.endpointSlices(t)
	c.api.lists <- listScript{body: sliceList("50", "", sliceJSON("orders-a", "1", object{"metadata": object{"name": "orders-a", "annotations": object{"pad": strings.Repeat("a", MaxBodyBytes)}}}))}
	c.api.lists <- listScript{body: sliceList("51", "page-2", sliceJSON("orders-a", "1", nil))}
	c.api.lists <- listScript{body: sliceList("51", "", sliceJSON("orders-b", "2", nil))}
	got, state, more, err := e.List(t.Context(), "shop", "orders")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "orders-a" || got[1].Name != "orders-b" || state != "51" || more {
		t.Errorf("List = %+v at %q, more %v", got, state, more)
	}
	var asked []string
	for _, r := range c.api.requests() {
		asked = append(asked, r.query.Get("resourceVersion")+"/"+r.query.Get("limit")+"/"+r.query.Get("continue"))
	}
	if want := []string{"0/500/", "/250/", "/250/page-2"}; !slices.Equal(asked, want) {
		t.Errorf("asked for (resourceVersion/limit/continue) %v, want %v", asked, want)
	}
}

func TestEndpointSlicesListBounds(t *testing.T) {
	// A Service adds at most MaxServiceEndpoints Endpoints and
	// MaxServiceSlices EndpointSlices, the first by name whatever order the
	// API server answers in, and no page past them is read.
	full := func(name string, n int) string { return sliceJSON(name, "1", object{"endpoints": many(n)}) }
	var large, small []string
	for i := range 11 {
		large = append(large, full(fmt.Sprintf("s-%02d", 10-i), 1000))
	}
	for i := range MaxServiceSlices + 1 {
		small = append(small, full(fmt.Sprintf("s-%04d", i), 0))
	}
	for _, tc := range []struct {
		name   string
		pages  []string
		slices int
		last   string
		more   bool
	}{
		{"all of a Service at the bound", []string{sliceList("9", "", large[1:]...)}, 10, "s-09", false},
		{"one EndpointSlice too many", []string{sliceList("9", "", large...)}, 10, "s-09", true},
		{"a page past the bound", []string{sliceList("9", "next", large[1:]...)}, 10, "s-09", true},
		{"too many empty EndpointSlices", []string{sliceList("9", "", small...)}, MaxServiceSlices, fmt.Sprintf("s-%04d", MaxServiceSlices-1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			e := c.endpointSlices(t)
			for _, p := range tc.pages {
				c.api.lists <- listScript{body: p}
			}
			got, _, more, err := e.List(t.Context(), "shop", "orders")
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.slices || got[len(got)-1].Name != tc.last || more != tc.more {
				t.Errorf("List = %d EndpointSlices up to %s, more %v; want %d up to %s, more %v",
					len(got), got[len(got)-1].Name, more, tc.slices, tc.last, tc.more)
			}
			if n := len(c.api.requests()); n != len(tc.pages) {
				t.Errorf("%d requests, want %d", n, len(tc.pages))
			}
		})
	}
}

func TestEndpointSlicesListFailures(t *testing.T) {
	// A failure names the Service and its reason, with the permission a
	// refusal asks for.
	for _, tc := range []struct {
		name string
		list listScript
		want string
	}{
		{"forbidden", listScript{status: http.StatusForbidden}, "may not read the EndpointSlices of Service shop/orders (it needs list and watch on endpointslices.discovery.k8s.io)"},
		{"unauthorized", listScript{status: http.StatusUnauthorized}, "refused the service account token for the EndpointSlices of Service shop/orders"},
		{"server error", listScript{status: http.StatusInternalServerError}, "answered 500 Internal Server Error for the EndpointSlices"},
		{"no resourceVersion", listScript{body: sliceList("", "")}, "without a resourceVersion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			e := c.endpointSlices(t)
			c.api.lists <- tc.list
			if _, _, _, err := e.List(t.Context(), "shop", "orders"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("List = %v, want %q", err, tc.want)
			}
		})
	}
	t.Run("no answer", func(t *testing.T) {
		c := newCluster(t)
		e := c.endpointSlices(t)
		c.api.lists <- listScript{}
		errs := make(chan error, 1)
		go func() {
			_, _, _, err := e.List(t.Context(), "shop", "orders")
			errs <- err
		}()
		c.advance(t, RequestTimeout)
		if err := <-errs; !errors.Is(err, ErrTimeout) {
			t.Errorf("List = %v, want a timeout after RequestTimeout", err)
		}
	})
	t.Run("connection refused", func(t *testing.T) {
		c := newCluster(t)
		e := c.endpointSlices(t)
		c.api.srv.Close()
		if _, _, _, err := e.List(t.Context(), "shop", "orders"); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("List = %v, want the refused connection", err)
		}
	})
}

// advance waits until a timer due in d is armed, then moves the clock on
// by d.
func (c *cluster) advance(t *testing.T, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()
	if err := c.clk.BlockUntilDue(ctx, c.clk.Now().Add(d)); err != nil {
		t.Fatalf("no timer due in %v was armed", d)
	}
	c.clk.Advance(d)
}

// recorder tells what a Follow told, in words.
type recorder struct {
	t  *testing.T
	ch chan string
}

func (r *recorder) Listed(s []EndpointSlice, more bool) {
	line := "listed"
	for _, x := range s {
		line += " " + x.Name + "(" + strconv.Itoa(len(x.Endpoints)) + ")"
	}
	if more {
		line += " and more"
	}
	r.ch <- line
}

func (r *recorder) Changed(s EndpointSlice) {
	r.ch <- "changed " + s.Name + "(" + strconv.Itoa(len(s.Endpoints)) + ")"
}
func (r *recorder) Deleted(name string) { r.ch <- "deleted " + name }
func (r *recorder) Current()            { r.ch <- "current" }
func (r *recorder) Failed(err error)    { r.ch <- "failed: " + err.Error() }

// want waits for the next line, which must contain each of parts.
func (r *recorder) want(parts ...string) {
	r.t.Helper()
	select {
	case got := <-r.ch:
		for _, p := range parts {
			if !strings.Contains(got, p) {
				r.t.Fatalf("told %q, want %q", got, p)
			}
		}
	case <-time.After(waitLimit):
		r.t.Fatalf("nothing told, want %q", parts)
	}
}

// followSlices follows Service shop/orders from start; the n-th failure in
// a row waits n minutes.
func (c *cluster) followSlices(t *testing.T, start Start) *recorder {
	t.Helper()
	return followOrders(t, c.endpointSlices(t), start)
}

// followOrders is followSlices on e.
func followOrders(t *testing.T, e *EndpointSlices, start Start) *recorder {
	t.Helper()
	r := &recorder{t: t, ch: make(chan string, 64)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.Follow(ctx, "shop", "orders", start, func(n int) time.Duration { return time.Duration(n) * time.Minute }, r)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return r
}

// asked returns the list and watch requests so far: "list <resourceVersion>"
// and "watch <resourceVersion>".
func (c *cluster) asked() []string {
	var out []string
	for _, r := range c.api.requests() {
		verb := "list "
		if r.query.Get("watch") == "true" {
			verb = "watch "
		}
		out = append(out, verb+r.query.Get("resourceVersion"))
	}
	return out
}

// waitAsked waits until the requests are want.
func (c *cluster) waitAsked(t *testing.T, want ...string) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for !slices.Equal(c.asked(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("asked %q, want %q", c.asked(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFollowTellsEveryChange(t *testing.T) {
	// A Follow lists, then watches from the list's resourceVersion with
	// bookmarks and a time limit, and tells each change.
	c := newCluster(t)
	c.api.lists <- listScript{body: sliceList("10", "", sliceJSON("orders-a", "4", object{"endpoints": many(2)}))}
	c.api.watches <- watchScript{events: []string{
		event("ADDED", sliceJSON("orders-b", "11", object{"endpoints": many(1)})),
		event("MODIFIED", sliceJSON("orders-a", "12", object{"endpoints": many(3)})),
		bookmark("15"),
		event("DELETED", sliceJSON("orders-b", "16", nil)),
	}, end: true}
	c.api.watches <- watchScript{}
	r := c.followSlices(t, Start{})
	r.want("listed orders-a(2)")
	r.want("changed orders-b(1)")
	r.want("changed orders-a(3)")
	r.want("current")
	r.want("deleted orders-b")
	c.waitAsked(t, "list 0", "watch 10", "watch 16")
	q := c.api.requests()[1].query
	secs, _ := strconv.Atoi(q.Get("timeoutSeconds"))
	if q.Get("allowWatchBookmarks") != "true" || q.Get("labelSelector") != "kubernetes.io/service-name=orders" || secs < 300 || secs > 600 {
		t.Errorf("watch query = %v, want bookmarks, the Service's label and 5 to 10 minutes", q)
	}
}

func TestFollowStartsFromAState(t *testing.T) {
	// A Follow with the state of an earlier list watches from there and
	// lists nothing. A bookmark moves the resourceVersion the next watch
	// starts from.
	c := newCluster(t)
	c.api.watches <- watchScript{events: []string{bookmark("70")}, end: true}
	c.api.watches <- watchScript{}
	r := c.followSlices(t, Start{State: "60"})
	r.want("current")
	c.waitAsked(t, "watch 60", "watch 70")
}

func TestFollowListsAgainWhenExpired(t *testing.T) {
	// An expired resourceVersion, answered to the watch or in its stream,
	// lists the latest state again at once: no failure.
	for _, tc := range []struct {
		name  string
		watch watchScript
	}{
		{"410 to the watch", watchScript{status: http.StatusGone}},
		{"410 in the stream", watchScript{events: []string{event("ERROR", statusBody(http.StatusGone))}, end: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			c.api.watches <- tc.watch
			c.api.lists <- listScript{body: sliceList("90", "", sliceJSON("orders-c", "88", nil))}
			c.api.watches <- watchScript{}
			r := c.followSlices(t, Start{State: "5"})
			r.want("listed orders-c(0)")
			c.waitAsked(t, "watch 5", "list ", "watch 90")
		})
	}
}

func TestFollowBacksOffWhenAFreshListExpires(t *testing.T) {
	// A watch refused as expired right after its own list is a failure, so
	// lists do not follow each other without a pause.
	c := newCluster(t)
	c.api.lists <- listScript{body: sliceList("90", "")}
	c.api.watches <- watchScript{status: http.StatusGone}
	c.api.lists <- listScript{body: sliceList("91", "")}
	c.api.watches <- watchScript{}
	r := c.followSlices(t, Start{})
	r.want("listed")
	r.want("failed", "resourceVersion expired")
	c.waitAsked(t, "list 0", "watch 90")
	c.advance(t, time.Minute)
	r.want("listed")
	c.waitAsked(t, "list 0", "watch 90", "list ", "watch 91")
}

func TestFollowRetriesFailuresWithBackoff(t *testing.T) {
	// Each failure in a row is told and waits longer; a watch that stays
	// open starts the count again. A failed watch is opened again from the
	// same resourceVersion, without a list.
	c := newCluster(t)
	c.api.lists <- listScript{status: http.StatusInternalServerError}
	c.api.lists <- listScript{status: http.StatusForbidden}
	c.api.lists <- listScript{body: sliceList("20", "")}
	c.api.watches <- watchScript{status: http.StatusForbidden}
	c.api.watches <- watchScript{events: []string{bookmark("21")}, end: true}
	c.api.watches <- watchScript{status: http.StatusInternalServerError}
	c.api.watches <- watchScript{}
	r := c.followSlices(t, Start{})
	r.want("failed", "answered 500")
	c.advance(t, time.Minute)
	r.want("failed", "may not read")
	c.advance(t, 2*time.Minute)
	r.want("listed")
	r.want("failed", "may not read")
	c.advance(t, 3*time.Minute)
	r.want("current")
	r.want("failed", "answered 500")
	c.advance(t, time.Minute)
	c.waitAsked(t, "list 0", "list 0", "list 0", "watch 20", "watch 20", "watch 21", "watch 21")
}

func TestFollowWaitsAfterEarlierFailures(t *testing.T) {
	// The failures before a Follow count: its first list waits for the
	// backoff after them.
	c := newCluster(t)
	c.api.lists <- listScript{status: http.StatusInternalServerError}
	r := c.followSlices(t, Start{Failures: 2})
	c.advance(t, 2*time.Minute)
	r.want("failed")
	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()
	if err := c.clk.BlockUntilDue(ctx, c.clk.Now().Add(3*time.Minute)); err != nil {
		t.Error("the third failure in a row does not wait backoff(3)")
	}
}

func TestFollowToleratesOneWatchThatEndsAtOnce(t *testing.T) {
	// A watch that ends as soon as it opens is opened again at once; the
	// second in a row is a failure.
	c := newCluster(t)
	c.api.watches <- watchScript{end: true}
	c.api.watches <- watchScript{end: true}
	c.api.watches <- watchScript{}
	r := c.followSlices(t, Start{State: "7"})
	r.want("failed", "ends the watch as soon as it opens")
	c.waitAsked(t, "watch 7", "watch 7")
	c.advance(t, time.Minute)
	c.waitAsked(t, "watch 7", "watch 7", "watch 7")
}

func TestFollowAQuietWatchIsCurrent(t *testing.T) {
	// A watch without an event is current once it stayed open for a second;
	// a failure in its stream afterwards only opens the next one.
	c := newCluster(t)
	more := make(chan string)
	c.api.watches <- watchScript{more: more}
	c.api.watches <- watchScript{}
	r := c.followSlices(t, Start{State: "7"})
	c.advance(t, watchSettle)
	r.want("current")
	more <- event("ERROR", statusBody(http.StatusInternalServerError))
	c.waitAsked(t, "watch 7", "watch 7")
	c.advance(t, watchSettle)
	r.want("current")
}

func TestFollowFailsOnAnErrorEvent(t *testing.T) {
	// An error event that opens a stream is a failure with its status.
	c := newCluster(t)
	c.api.watches <- watchScript{events: []string{event("ERROR", statusBody(http.StatusInternalServerError))}}
	r := c.followSlices(t, Start{State: "7"})
	r.want("failed", "answered 500")
}

func TestFollowReplacesAWatchThatNeverEnds(t *testing.T) {
	// A watch still open after the API server was to end it is dead and
	// replaced; one that does not open within RequestTimeout is a failure.
	c := newCluster(t)
	c.api.watches <- watchScript{}
	c.api.watches <- watchScript{hang: true}
	r := c.followSlices(t, Start{State: "7"})
	c.advance(t, watchSettle)
	r.want("current")
	secs, _ := strconv.Atoi(c.api.requests()[0].query.Get("timeoutSeconds"))
	c.advanceToTimer(t, time.Duration(secs)*time.Second)
	c.waitAsked(t, "watch 7", "watch 7")
	c.advance(t, RequestTimeout)
	r.want("failed", "timed out")
}

// lateAnswer is a transport that answers a request only once it has ended,
// with the empty 200 net/http writes for a handler that returned without
// an answer when its client left: the transport hands that back when it
// races the end of the request. waiting receives a value as a request
// starts to wait.
type lateAnswer struct{ waiting chan struct{} }

// RoundTrip implements http.RoundTripper.
func (a lateAnswer) RoundTrip(r *http.Request) (*http.Response, error) {
	a.waiting <- struct{}{}
	<-r.Context().Done()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: http.NoBody, Request: r}, nil
}

func TestFollowFailsWhenAWatchOpensLate(t *testing.T) {
	// A watch whose answer comes past RequestTimeout did not open, which is
	// a failure that waits its backoff, not a watch that ended at once.
	c := newCluster(t)
	client, err := NewInCluster(c.options())
	if err != nil {
		t.Fatal(err)
	}
	late := lateAnswer{waiting: make(chan struct{}, 8)}
	client.cfg.WrapTransport = func(http.RoundTripper) http.RoundTripper { return late }
	e, err := client.EndpointSlices()
	if err != nil {
		t.Fatal(err)
	}
	r := followOrders(t, e, Start{State: "7"})
	for n := range 2 {
		<-late.waiting
		c.advance(t, RequestTimeout)
		r.want("failed", "timed out")
		c.advance(t, time.Duration(n+1)*time.Minute)
	}
}

// advanceToTimer moves the clock on by at least d, until the one timer
// armed fires. The last step is a jump, so what the timer wakes sees only
// its end, wherever in it the timer was due.
func (c *cluster) advanceToTimer(t *testing.T, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()
	if err := c.clk.BlockUntil(ctx, 1); err != nil {
		t.Fatal("no timer was armed")
	}
	c.clk.Advance(d)
	if c.clk.Pending() != 1 {
		t.Fatalf("the watch ended within the %v the API server was given", d)
	}
	c.clk.Jump(RequestTimeout + time.Second)
}

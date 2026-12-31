// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package routing

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// revision is what a Bundle says of the AIModel of TestStateAcrossRevisions: the
// candidate a at the account one, and b at the account two.
type revision struct {
	name     string
	spec     v1alpha1.AIModelSpec
	one, two v1alpha1.AIProviderSpec
}

// newRevision returns the first Revision. No two share a pointer, as the values of two
// Bundles never do.
func newRevision() *revision {
	key := func() *v1alpha1.AICredentials {
		return &v1alpha1.AICredentials{APIKey: &v1alpha1.SecretValue{SecretRef: v1alpha1.SecretRef{Provider: v1alpha1.SecretProviderEnv, Name: "KEY"}}}
	}
	return &revision{
		name: "chat",
		spec: v1alpha1.AIModelSpec{Strategy: latency, Candidates: []v1alpha1.AIModelCandidate{
			{Name: "a", Provider: "one", Model: "gpt"}, {Name: "b", Provider: "two", Model: "gpt"},
		}},
		one: v1alpha1.AIProviderSpec{Dialect: openai, BaseURL: "https://one.example.com", Credentials: key()},
		two: v1alpha1.AIProviderSpec{Dialect: openai, BaseURL: "https://two.example.com", Credentials: key()},
	}
}

// model returns the AIModel of the Revision.
func (r *revision) model(t *testing.T) *modelcall.Model {
	t.Helper()
	return modelcalltest.Model(t, r.name, r.spec, []*modelcall.Provider{modelcalltest.Provider(t, "one", r.one), modelcalltest.Provider(t, "two", r.two)})
}

// TestStateAcrossRevisions: a Revision that leaves the provider account and the model
// of a candidate alone keeps what the Node knows of it, and any other one starts anew.
func TestStateAcrossRevisions(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(*revision)
		kept   bool
	}{
		{"nothing", func(*revision) {}, true},
		{"its weight", func(r *revision) { r.spec.Candidates[0].Weight = ptr(int32(7)) }, true},
		{"its condition", func(r *revision) { r.spec.Candidates[0].When = "true" }, true},
		{"the order of the candidates", func(r *revision) { slices.Reverse(r.spec.Candidates) }, true},
		{"a candidate before it", func(r *revision) {
			r.spec.Candidates = append([]v1alpha1.AIModelCandidate{{Name: "c", Provider: "two", Model: "other"}}, r.spec.Candidates...)
		}, true},
		{"the other candidate", func(r *revision) { r.spec.Candidates[1].Model, r.two.BaseURL = "other", "https://three.example.com" }, true},
		{"the limits", func(r *revision) { r.spec.Limits = &v1alpha1.AIModelLimits{MaxAttempts: ptr(int32(3))} }, true},
		{"the prices of its account", func(r *revision) { r.one.Pricing = &v1alpha1.Pricing{Currency: "EUR", Version: "2"} }, true},
		{"the token estimate of its account", func(r *revision) { r.one.TokenEstimate = &v1alpha1.TokenEstimate{Ratio: ptr(v1alpha1.Decimal("1.2"))} }, true},
		{"its model", func(r *revision) { r.spec.Candidates[0].Model = "gpt-next" }, false},
		{"its name", func(r *revision) { r.spec.Candidates[0].Name = "c" }, false},
		{"the name of the AIModel", func(r *revision) { r.name = "talk" }, false},
		{"its account", func(r *revision) { r.spec.Candidates[0].Provider = "two" }, false},
		{"the baseUrl of its account", func(r *revision) { r.one.BaseURL = "https://eu.one.example.com" }, false},
		{"the credentials of its account", func(r *revision) { r.one.Credentials.APIKey.SecretRef.Name = "OTHER_KEY" }, false},
		{"the dialect of its account", func(r *revision) { r.one.Dialect = mistral }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(newRevision().model(t))
			n.state.rand = lowest
			n.only(t, "a", answer{after: 100 * time.Millisecond})
			n.only(t, "b", answer{after: 200 * time.Millisecond})
			n.only(t, "a", status(http.StatusTooManyRequests, "", "Retry-After", "60"))

			r := newRevision()
			c.change(r)
			if err := n.publish(r.model(t)).Close(); err != nil {
				t.Fatal(err)
			}
			// What is known of a is its cooldown, and its time to first token, the best
			// one of all.
			var cools, fastest bool
			for i, m := range n.model.Candidates {
				if m.Name == "a" || c.name == "its name" && m.Name == "c" {
					e := n.router.(*router).entries[i]
					d, ok := e.firstToken(false)
					cools, fastest = e.cooling(n.clk.Now()), ok && d == 100*time.Millisecond
				}
			}
			if cools != c.kept || fastest != c.kept {
				t.Errorf("a still cools: %v, and its time to first token is known: %v, want %v", cools, fastest, c.kept)
			}
			body := strings.Replace(chat, `"chat"`, `"`+r.name+`"`, 1)
			x := modelcalltest.New(t, modelcalltest.Request{Body: body, Models: []*modelcall.Model{n.model}})
			first := n.router.Route(modelcall.Query{Call: x.Call, Vars: x.Vars()}).Next()
			if passed := first.Name != "a" && first.Name != "c"; c.kept && !passed {
				t.Errorf("the first candidate is %s, want b, since a cools", first.Name)
			}
		})
	}
}

// TestStateEndsWithTheLastSnapshot: what the Node knows of a candidate lives as long as
// one open snapshot names it, whatever number of them does.
func TestStateEndsWithTheLastSnapshot(t *testing.T) {
	m := aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...)
	n := newNode(m)
	n.answers["a"] = []answer{status(http.StatusTooManyRequests, "", "Retry-After", "3600"), {}}
	n.asks(t, "a b")

	first := n.publish(m)
	second := n.publish(m)
	for _, set := range []*Set{first, first, second, first} {
		// A snapshot is closed once, but nothing is lost if one is closed again.
		if err := set.Close(); err != nil {
			t.Fatal(err)
		}
		n.asks(t, "b")
	}
	if err := n.publish(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("b")...)).Close(); err != nil {
		t.Fatal(err)
	}
	if err := n.publish(m).Close(); err != nil {
		t.Fatal(err)
	}
	n.asks(t, "a")
	if err := n.set.Close(); err != nil {
		t.Fatal(err)
	}
	if left := len(n.state.entries); left != 0 {
		t.Errorf("the State holds %d candidates that no snapshot names", left)
	}
}

// TestStateIsBounded: however many Revisions there are, the State holds the candidates
// of the open ones.
func TestStateIsBounded(t *testing.T) {
	n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...))
	for i := range 100 {
		m := aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, candidate{name: "a", model: fmt.Sprintf("gpt-%d", i)}, candidate{name: "b"}, candidate{name: fmt.Sprintf("c%d", i)})
		if err := n.publish(m).Close(); err != nil {
			t.Fatal(err)
		}
		entries := 0
		for _, of := range n.state.entries {
			entries += len(of)
		}
		if entries != 3 {
			t.Fatalf("the State holds %d candidates after %d Revisions, want the 3 of the last one", entries, i+1)
		}
	}
}

// TestUpstreamsShareACandidate: an AIModel behind two Upstreams is one to the provider,
// so what the one learns of a candidate holds for the other.
func TestUpstreamsShareACandidate(t *testing.T) {
	n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...))
	n.answers["a"] = []answer{lost(dialect.FailureRateLimit), {}}
	other := n.set.Router(n.model, 5*time.Second)
	n.asks(t, "a b")
	n.router, other = other, n.router
	n.clk.Advance(29 * time.Second)
	n.asks(t, "b")
	n.clk.Advance(time.Second)
	n.asks(t, "a")
	n.router = other
	n.asks(t, "a")
}

// TestRevisionInTheMiddle: a request ends in the snapshot that it started in, whatever
// is published meanwhile, and what it learns holds for the new one.
func TestRevisionInTheMiddle(t *testing.T) {
	before := aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...)
	after := aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, candidate{name: "a", weight: ptr(int32(3))}, candidate{name: "c"})
	n := newNode(before)
	var old *Set
	limited := status(http.StatusTooManyRequests, "", "Retry-After", "60")
	limited.meanwhile = func() { old = n.publish(after) }
	n.answers["a"] = []answer{limited, {}}
	n.asks(t, "a b")
	n.asks(t, "c")
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	n.asks(t, "c")
	n.clk.Advance(time.Minute)
	n.asks(t, "a")
}

// TestDefaults: a State without options goes by the real clock and draws for itself.
func TestDefaults(t *testing.T) {
	s := New(Options{})
	m := aimodel(t, v1alpha1.AIModelSpec{Strategy: weighted}, named("a", "b")...)
	n := &node{clk: clocktest.New(s.clk.Now()), state: s}
	n.publish(m)
	if got := n.firsts(t, 100); got["a"]+got["b"] != 100 {
		t.Errorf("100 requests went to %v", got)
	}
}

// snapshot is one snapshot of TestManyRequestsAtOnce with the requests that use it.
type snapshot struct {
	set    *Set
	router modelcall.Router
	model  int
	users  sync.WaitGroup
}

// TestManyRequestsAtOnce: requests go through the Routers of a Node on any number of
// goroutines while Revisions come and go and the time runs. The race detector watches
// what they share.
func TestManyRequestsAtOnce(t *testing.T) {
	const clients, requests, revisions = 16, 60, 200
	clk := clocktest.New(start())
	state := New(Options{Clock: clk})
	var models []*modelcall.Model
	for _, strategy := range []v1alpha1.AIModelStrategy{latency, weighted, cost, fallback} {
		models = append(models, aimodel(t, v1alpha1.AIModelSpec{Strategy: strategy},
			candidate{name: "a", input: "1", output: "1"}, candidate{name: "b", input: "2", output: "2"}, candidate{name: "c", provider: "b", model: "other"}))
	}
	publish := func(i int) *snapshot {
		s := &snapshot{set: state.NewSet(), model: i % len(models)}
		s.router = s.set.Router(models[s.model], time.Millisecond)
		return s
	}
	var mu sync.Mutex
	current := publish(0)

	var work sync.WaitGroup
	problems := make(chan string, clients)
	for client := range clients {
		// Every request of a client, for each of the models.
		calls := make([][]*modelcalltest.Exchange, requests)
		for i := range calls {
			for _, m := range models {
				calls[i] = append(calls[i], modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}, Input: 10, Output: ptr(int64(10))}))
			}
		}
		work.Go(func() {
			for i := range requests {
				mu.Lock()
				s := current
				s.users.Add(1)
				mu.Unlock()
				problem := routeOne(s.router, calls[i][s.model], clk, client*requests+i)
				s.users.Done()
				if problem != "" {
					problems <- problem
					return
				}
			}
		})
	}
	for i := range revisions {
		next := publish(i + 1)
		mu.Lock()
		before := current
		current = next
		mu.Unlock()
		before.users.Wait()
		if err := before.set.Close(); err != nil {
			t.Error(err)
		}
		clk.Advance(100 * time.Microsecond)
	}
	work.Wait()
	close(problems)
	for p := range problems {
		t.Error(p)
	}
	if err := current.set.Close(); err != nil {
		t.Error(err)
	}
	if left := len(state.entries); left != 0 {
		t.Errorf("the State holds %d candidates that no snapshot names", left)
	}
}

// routeOne routes one request whose attempts end in a way that seed decides, and says
// what is wrong with the candidates that it gets.
func routeOne(router modelcall.Router, x *modelcalltest.Exchange, clk *clocktest.Fake, seed int) string {
	classes := []dialect.FailureClass{0, dialect.FailureRateLimit, dialect.FailureServer, dialect.FailureSpendCap, dialect.FailurePreContent}
	routing := router.Route(modelcall.Query{Call: x.Call, Vars: x.Vars()})
	var asked []string
	for c := routing.Next(); c != nil; c = routing.Next() {
		if slices.Contains(asked, c.Name) {
			return fmt.Sprintf("%s was chosen twice, after %q", c.Name, asked)
		}
		asked = append(asked, c.Name)
		a := x.Call.Begin(c, clk.Now())
		class := classes[(seed+len(asked))%len(classes)]
		if class == 0 {
			// Every other answer is committed before its first content.
			tell := routing.Served
			if seed%2 == 0 {
				routing.Served(a)
				tell = routing.Began
			}
			a.FirstContent = clk.Now()
			tell(a)
			a.End(clk.Now(), modelcall.End{Settlement: usage.SettlementReported})
			return ""
		}
		a.End(clk.Now(), modelcall.End{Settlement: usage.SettlementFailed, Failure: &modelcall.Failure{Class: class, Cooldown: 50 * time.Microsecond, Stated: seed%2 == 0}})
		if v := routing.Failed(a); v == modelcall.Fail {
			return fmt.Sprintf("a failure of the class %s ends the request", class)
		}
	}
	return ""
}

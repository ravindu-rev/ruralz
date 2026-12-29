// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// heard is a Report that keeps the Provider Fallbacks and the candidates whose dialect
// cannot express the request.
type heard struct {
	modelcall.Report
	fallbacks, unfit []string
}

// Unfit implements modelcall.Report.
func (h *heard) Unfit(call *modelcall.Call, c *modelcall.Candidate, err error) {
	h.unfit = append(h.unfit, fmt.Sprintf("%s of %s: %v", c.Name, call.Model().Name, err))
}

// Fallback implements modelcall.Report.
func (h *heard) Fallback(from, to *modelcall.Attempt) {
	h.fallbacks = append(h.fallbacks, fmt.Sprintf("%d %s %s to %d %s", from.Number, from.Candidate.Name, from.Failure.Class, to.Number, to.Candidate.Name))
}

// failed is the end of an attempt that got no answer for the client.
func failed(class dialect.FailureClass) modelcall.End {
	return modelcall.End{Settlement: usage.SettlementFailed, Failure: &modelcall.Failure{Class: class}}
}

// TestFallbackIsToldAsItHappens: a Provider Fallback is heard of when the attempt
// at another candidate begins, once for each, and nothing else is one.
func TestFallbackIsToldAsItHappens(t *testing.T) {
	const cheap, dear = 0, 1
	for _, c := range []struct {
		name string
		// at are the candidates of the attempts, each of which fails for its class.
		at    []int
		class []dialect.FailureClass
		want  []string
	}{
		{"an attempt that nothing follows", []int{cheap}, []dialect.FailureClass{dialect.FailureConnect}, nil},
		{"another try at the same candidate", []int{cheap, cheap}, []dialect.FailureClass{dialect.FailureConnect, dialect.FailureServer}, nil},
		{
			"the next candidate, after two tries",
			[]int{cheap, cheap, dear},
			[]dialect.FailureClass{dialect.FailureConnect, dialect.FailureServer, dialect.FailureRateLimit},
			[]string{"2 cheap server_error to 3 dear"},
		},
		{
			"the next candidate, and another try there",
			[]int{dear, cheap, cheap},
			[]dialect.FailureClass{dialect.FailureSpendCap, dialect.FailureServer, dialect.FailureServer},
			[]string{"1 dear spend_cap to 2 cheap"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := two(t, nil)
			x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
			h := &heard{}
			x.Call.Routed(len(m.Candidates), h)
			for i, at := range c.at {
				modelcalltest.Attempted(x.Call, m.Candidates[at], failed(c.class[i]))
			}
			if !slices.Equal(h.fallbacks, c.want) {
				t.Errorf("heard of %q, want %q", h.fallbacks, c.want)
			}
		})
	}
}

// TestNobodyHears: a call whose Router names no Report has its attempts all the
// same.
func TestNobodyHears(t *testing.T) {
	m := two(t, nil)
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
	x.Call.Routed(len(m.Candidates), nil)
	for _, to := range m.Candidates {
		if !x.Call.Unfit(to, dialect.Refuse("dimensions", "is not for this model")) {
			t.Errorf("Unfit(%s) = false for a refusal", to.Name)
		}
		modelcalltest.Attempted(x.Call, to, failed(dialect.FailureConnect))
	}
	if n := len(x.Call.Attempts()); n != 2 {
		t.Errorf("%d attempts, want 2", n)
	}
}

// TestUnfit: only a refusal of the request is about the dialect of a candidate, and the
// Report hears of each candidate that has one, once.
func TestUnfit(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, false},
		{"a refusal", dialect.Refuse("dimensions", "is not for this model"), true},
		{"a refusal inside of another error", fmt.Errorf("translate: %w", dialect.Refuse("dimensions", "is not for this model")), true},
		{"a body that is too large", fmt.Errorf("translate: %w", jsonval.ErrTooLarge), false},
		{"no room", filter.ErrBudget, false},
		{"another error", errors.New("broken"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := two(t, nil)
			x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
			h, told := &heard{}, []string(nil)
			x.Call.Routed(len(m.Candidates), h)
			for _, to := range m.Candidates {
				if c.want {
					told = append(told, fmt.Sprintf("%s of %s: %v", to.Name, m.Name, c.err))
				}
				if x.Call.Misfit(to) {
					t.Errorf("Misfit(%s) = true before anybody has said so", to.Name)
				}
				if got := x.Call.Unfit(to, c.err); got != c.want {
					t.Errorf("Unfit(%s, %v) = %v, want %v", to.Name, c.err, got, c.want)
				}
				if got := x.Call.Misfit(to); got != c.want {
					t.Errorf("Misfit(%s) = %v behind %v, want %v", to.Name, got, c.err, c.want)
				}
			}
			if got := x.Call.Exhausted().Status == http.StatusBadRequest; got != c.want {
				t.Errorf("the client is told that its request is at fault: %v, want %v", got, c.want)
			}
			if !slices.Equal(h.unfit, told) {
				t.Errorf("heard of %q, want %q", h.unfit, told)
			}
		})
	}
}

// TestExhaustedByARefusal is what the client gets where the request itself is
// refused: by a provider, for what it is or for a content policy, or because no
// candidate has a dialect for it.
func TestExhaustedByARefusal(t *testing.T) {
	invalid, policy, limit, down := failed(dialect.FailureInvalid), failed(dialect.FailureContentPolicy), failed(dialect.FailureRateLimit), failed(dialect.FailureServer)
	for _, c := range []struct {
		name string
		// unfit is the number of candidates whose dialect cannot express the request.
		unfit    int
		eligible int
		attempts []modelcall.End
		status   int
		code     string
		detail   string
	}{
		{"the provider calls the request invalid", 0, 2, []modelcall.End{invalid}, http.StatusBadRequest, "RZ-AI-011", ""},
		{"the second provider does", 0, 2, []modelcall.End{limit, invalid}, http.StatusBadRequest, "RZ-AI-011", ""},
		{"a content policy", 0, 2, []modelcall.End{policy}, http.StatusBadRequest, "RZ-AI-012", ""},
		{"the content policies of both", 0, 2, []modelcall.End{policy, policy}, http.StatusBadRequest, "RZ-AI-012", ""},
		{"a content policy, then a server that is down", 0, 2, []modelcall.End{policy, down}, http.StatusBadRequest, "RZ-AI-012", ""},
		{"a content policy, then a rate limit", 0, 2, []modelcall.End{policy, limit}, http.StatusBadRequest, "RZ-AI-012", ""},
		{"a rate limit, then a content policy", 0, 2, []modelcall.End{limit, policy}, http.StatusBadRequest, "RZ-AI-012", ""},
		{"a content policy, then a provider that calls the request invalid", 0, 2, []modelcall.End{policy, invalid}, http.StatusBadRequest, "RZ-AI-011", ""},
		{"no dialect", 2, 2, nil, http.StatusBadRequest, "RZ-AI-002", "messages[0].content is refused by cheap"},
		{"the dialect of the only eligible candidate", 1, 1, nil, http.StatusBadRequest, "RZ-AI-002", "messages[0].content is refused by cheap"},
		{"one dialect, and an eligible candidate that nobody asked", 1, 2, nil, http.StatusServiceUnavailable, "RZ-AI-004", ""},
		{"one dialect, and an attempt that failed", 1, 2, []modelcall.End{down}, http.StatusBadGateway, "RZ-AI-005", ""},
		{"one dialect, and an attempt that met a rate limit", 1, 2, []modelcall.End{limit}, http.StatusServiceUnavailable, "RZ-AI-005", ""},
		{"no candidate is eligible", 0, 0, nil, http.StatusServiceUnavailable, "RZ-AI-004", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := two(t, nil)
			x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
			x.Call.Routed(c.eligible, nil)
			for _, to := range m.Candidates[:c.unfit] {
				x.Call.Unfit(to, dialect.Refuse("messages[0].content", "is refused by "+to.Name))
			}
			for i, e := range c.attempts {
				modelcalltest.Attempted(x.Call, m.Candidates[i], e)
			}
			err := x.Call.Exhausted()
			r, ok := x.Call.Refuse(err)
			if !ok || r.Status != c.status || r.Code != c.code || r.Detail != c.detail {
				t.Errorf("Exhausted() = %d %v, answered with %+v, want %d %s %q", err.Status, err, r, c.status, c.code, c.detail)
			}
		})
	}
}

// TestPromptTooLong: a prompt that is too long for each candidate, by the last attempt at
// each, is for the client to shorten. Any other failure among them may pass by itself.
func TestPromptTooLong(t *testing.T) {
	const cheap, dear = 0, 1
	long, down, limit, policy, invalid := dialect.FailureContextWindow, dialect.FailureServer, dialect.FailureRateLimit, dialect.FailureContentPolicy, dialect.FailureInvalid
	for _, c := range []struct {
		name string
		// at are the candidates of the attempts, each of which fails for its class.
		at     []int
		class  []dialect.FailureClass
		status int
		code   string
	}{
		{"for the only candidate tried", []int{cheap}, []dialect.FailureClass{long}, http.StatusBadRequest, "RZ-AI-011"},
		{"for both", []int{cheap, dear}, []dialect.FailureClass{long, long}, http.StatusBadRequest, "RZ-AI-011"},
		{"for both, the second time", []int{cheap, cheap, dear, dear}, []dialect.FailureClass{down, long, limit, long}, http.StatusBadRequest, "RZ-AI-011"},
		{"for the first, and the second is down", []int{cheap, dear}, []dialect.FailureClass{long, down}, http.StatusBadGateway, "RZ-AI-005"},
		{"for the second, and the first is down", []int{cheap, dear}, []dialect.FailureClass{down, long}, http.StatusBadGateway, "RZ-AI-005"},
		{"for one that is down the second time", []int{cheap, cheap}, []dialect.FailureClass{long, down}, http.StatusBadGateway, "RZ-AI-005"},
		{"for the first, and the second is at its limit", []int{cheap, dear}, []dialect.FailureClass{long, limit}, http.StatusBadGateway, "RZ-AI-005"},
		{"for the second, and the first has refused it", []int{cheap, dear}, []dialect.FailureClass{policy, long}, http.StatusBadRequest, "RZ-AI-012"},
		{"for the first, and the second calls the request invalid", []int{cheap, dear}, []dialect.FailureClass{long, invalid}, http.StatusBadRequest, "RZ-AI-011"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := two(t, nil)
			x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
			x.Call.Routed(len(m.Candidates), nil)
			for i, at := range c.at {
				modelcalltest.Attempted(x.Call, m.Candidates[at], failed(c.class[i]))
			}
			err := x.Call.Exhausted()
			if r, ok := x.Call.Refuse(err); !ok || r.Status != c.status || r.Code != c.code {
				t.Errorf("Exhausted() = %d %v, answered with %+v, want %d %s", err.Status, err, r, c.status, c.code)
			}
		})
	}
}

// TestUnfitForTheProviderOfAStoredID: a request that names stored state may use the
// candidates of one provider alone, so its dialect decides.
func TestUnfitForTheProviderOfAStoredID(t *testing.T) {
	m := two(t, nil)
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	x.Call.Decode(modelcall.Decoded{Request: r.Decoded, Model: m, Candidates: m.Candidates[1:]})
	x.Call.Unfit(m.Candidates[1], dialect.Refuse("messages[0].content", "is refused"))
	if err := x.Call.Exhausted(); err.Status != http.StatusBadRequest || !strings.Contains(err.Error(), "dear") {
		t.Errorf("Exhausted() = %d %v, want 400 for what the candidate dear refuses", err.Status, err)
	}
}

// TestPolicyRefusal is the refusal that the client gets in the end, as the provider
// gave it where it came as an answer.
func TestPolicyRefusal(t *testing.T) {
	answer := modelcall.End{Settlement: usage.SettlementReported, Stop: dialect.StopPolicy, Failure: &modelcall.Failure{Class: dialect.FailureContentPolicy}}
	invalid, policy, down := failed(dialect.FailureInvalid), failed(dialect.FailureContentPolicy), failed(dialect.FailureServer)
	for _, c := range []struct {
		name     string
		attempts []modelcall.End
		// want is the number of the attempt, 0 for none.
		want int
		stop dialect.Stop
	}{
		{"no attempt", nil, 0, dialect.StopNone},
		{"another failure", []modelcall.End{down}, 0, dialect.StopNone},
		{"an answer", []modelcall.End{answer}, 1, dialect.StopPolicy},
		{"an answer, then another failure", []modelcall.End{answer, down}, 1, dialect.StopPolicy},
		{"an answer, then an error", []modelcall.End{answer, policy}, 2, dialect.StopNone},
		{"an error, then an answer", []modelcall.End{policy, answer}, 2, dialect.StopPolicy},
		{"an answer, then a provider that calls the request invalid", []modelcall.End{answer, invalid}, 0, dialect.StopNone},
		{"an attempt that the client has left", []modelcall.End{policy, {Settlement: usage.SettlementDisconnect}}, 1, dialect.StopNone},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := two(t, nil)
			x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
			for i, e := range c.attempts {
				modelcalltest.Attempted(x.Call, m.Candidates[i], e)
			}
			got := x.Call.PolicyRefusal()
			if (got != nil) != (c.want != 0) || got != nil && (got.Number != c.want || got.Stop != c.stop) {
				t.Errorf("PolicyRefusal() = %+v, want attempt %d with the stop %s", got, c.want, c.stop)
			}
		})
	}
}

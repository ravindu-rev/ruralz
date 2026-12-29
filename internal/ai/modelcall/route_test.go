// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
)

// inOrder is a Router that takes the candidates in the order of the list and goes
// on after every failure but one of the request.
type inOrder struct {
	call   *modelcall.Call
	left   []*modelcall.Candidate
	told   []string
	served *modelcall.Attempt
}

// Route implements modelcall.Router.
func (r *inOrder) Route(q modelcall.Query) modelcall.Routing {
	r.call, r.left = q.Call, slices.Clone(q.Call.Candidates())
	r.left = slices.DeleteFunc(r.left, func(c *modelcall.Candidate) bool { return q.Open != nil && q.Open(c) })
	return r
}

// Next implements modelcall.Routing.
func (r *inOrder) Next() *modelcall.Candidate {
	if len(r.left) == 0 || !r.call.Another() {
		return nil
	}
	c := r.left[0]
	r.left = r.left[1:]
	return c
}

// Failed implements modelcall.Routing.
func (r *inOrder) Failed(a *modelcall.Attempt) modelcall.Verdict {
	verdict := modelcall.Fallback
	switch a.Failure.Class {
	case dialect.FailureInvalid:
		verdict = modelcall.Fail
	case dialect.FailureServer:
		verdict = modelcall.Retry
	default:
	}
	r.told = append(r.told, a.Candidate.Name+" "+verdict.String())
	return verdict
}

// Served implements modelcall.Routing.
func (r *inOrder) Served(a *modelcall.Attempt) { r.served = a }

// Began implements modelcall.Routing. The times of the candidates do not matter here.
func (*inOrder) Began(*modelcall.Attempt) {}

// Cooldown implements modelcall.Routing. No candidate ever cools.
func (*inOrder) Cooldown(func(*modelcall.Candidate) bool) (time.Duration, bool) { return 0, false }

// TestRoutingSeam runs the loop that the documentation of Routing gives: what the
// Forwarder asks, and what it tells after each attempt.
func TestRoutingSeam(t *testing.T) {
	failed := func(class dialect.FailureClass) modelcall.End {
		return modelcall.End{Settlement: usage.SettlementFailed, Failure: &modelcall.Failure{Class: class}}
	}
	served := modelcall.End{Settlement: usage.SettlementReported}
	for _, c := range []struct {
		name   string
		ends   []modelcall.End
		open   string
		told   []string
		served string
		left   bool
	}{
		{"the first one answers", []modelcall.End{served}, "", nil, "cheap", true},
		{"a rate limit, then the next one", []modelcall.End{failed(dialect.FailureRateLimit), served}, "", []string{"cheap fallback"}, "dear", false},
		{"one retry, then the next one", []modelcall.End{failed(dialect.FailureServer), failed(dialect.FailureServer), served}, "", []string{"cheap retry", "cheap retry"}, "dear", false},
		{"a request that is at fault", []modelcall.End{failed(dialect.FailureInvalid)}, "", []string{"cheap fail"}, "", true},
		{"an open breaker", []modelcall.End{served}, "cheap", nil, "dear", false},
		{"none is left", []modelcall.End{failed(dialect.FailureConnect), failed(dialect.FailureConnect)}, "", []string{"cheap fallback", "dear fallback"}, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{two(t, nil)}})
			router := &inOrder{}
			routing := router.Route(modelcall.Query{
				Call: x.Call, Vars: x.Vars(), Open: func(to *modelcall.Candidate) bool { return to.Name == c.open },
			})
			ends := c.ends
			run := func(to *modelcall.Candidate) *modelcall.Attempt {
				a := modelcalltest.Attempted(x.Call, to, ends[0])
				ends = ends[1:]
				return a
			}
			answered := false
			for to := routing.Next(); to != nil && !answered; {
				for retries := 0; ; retries++ {
					a := run(to)
					if a.Failure == nil {
						routing.Served(a)
						answered = true
						break
					}
					verdict := routing.Failed(a)
					if answered = verdict == modelcall.Fail; verdict != modelcall.Retry || !x.Call.Another() || retries == 1 {
						break
					}
				}
				if !answered {
					to = routing.Next()
				}
			}
			if !slices.Equal(router.told, c.told) || len(ends) != 0 {
				t.Errorf("the routing was told %q, and %d attempts are left, want %q and none", router.told, len(ends), c.told)
			}
			if got := router.served; (got != nil) != (c.served != "") || got != nil && got.Candidate.Name != c.served {
				t.Errorf("served by %+v, want %q", got, c.served)
			}
			if left := len(router.left) > 0; left != c.left {
				t.Errorf("candidates are left: %v, want %v", left, c.left)
			}
		})
	}
}

// TestVerdicts have a word each, for a log.
func TestVerdicts(t *testing.T) {
	for v, want := range map[modelcall.Verdict]string{
		modelcall.Fail: "fail", modelcall.Fallback: "fallback", modelcall.Retry: "retry", modelcall.Verdict(9): "unknown",
	} {
		if got := v.String(); got != want {
			t.Errorf("Verdict(%d) = %q, want %q", v, got, want)
		}
	}
}

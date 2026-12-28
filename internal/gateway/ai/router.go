// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
)

// Listed is the Router of a model without another one: it asks its candidates in the
// order of the Bundle, each whose condition holds, once, and knows nothing of what
// earlier requests have met.
type Listed struct{}

var _ modelcall.Router = Listed{}

// Route implements modelcall.Router.
func (Listed) Route(q modelcall.Query) modelcall.Routing {
	l := &listed{call: q.Call, open: q.Open, report: q.Report}
	for _, c := range q.Call.Candidates() {
		eligible, err := true, error(nil)
		if c.When != nil {
			eligible, err = c.When.EvalBool(q.Vars)
		}
		switch {
		case err != nil:
			if q.Report != nil {
				q.Report.Skipped(c, err)
			}
		case eligible:
			l.left = append(l.left, c)
		}
	}
	q.Call.Routed(len(l.left), q.Report)
	return l
}

// listed is the Routing of Listed.
type listed struct {
	call   *modelcall.Call
	open   func(*modelcall.Candidate) bool
	report modelcall.Report
	left   []*modelcall.Candidate
}

// Next implements modelcall.Routing.
func (l *listed) Next() *modelcall.Candidate {
	for len(l.left) > 0 && l.call.Another() {
		c := l.left[0]
		if l.left = l.left[1:]; l.open == nil || !l.open(c) {
			return c
		}
	}
	return nil
}

// Failed implements modelcall.Routing by the fallback trigger matrix of
// docs/architecture/06-ai-llm-gateway.md "Provider Fallback".
func (l *listed) Failed(a *modelcall.Attempt) modelcall.Verdict {
	if l.report != nil {
		l.report.Failed(a)
	}
	switch a.Failure.Class {
	case dialect.FailureInvalid:
		return modelcall.Fail
	case dialect.FailureContentPolicy:
		if l.call.Model().ContentPolicyFallback() {
			return modelcall.Fallback
		}
		return modelcall.Fail
	case dialect.FailureRateLimit, dialect.FailureSpendCap, dialect.FailurePreContent, dialect.FailureCredential,
		dialect.FailureContextWindow, dialect.FailureUnknownModel:
		return modelcall.Fallback
	default:
		// A server that fails, or a Policy that asks for another attempt.
		return modelcall.Retry
	}
}

// Served implements modelcall.Routing.
func (*listed) Served(*modelcall.Attempt) {}

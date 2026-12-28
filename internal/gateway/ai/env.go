// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/isolation"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Env is what the AI Routes of a snapshot take from their Node. It never
// changes, and any number of requests read it at once.
type Env struct {
	// Clock times the attempts and the waits.
	Clock clock.Clock
	// Region is where the Node runs, its RURALZ_REGION, and "" where it has none. The
	// allowedRegions of a model are held against it.
	Region string
	// Estimator counts tokens. A Node has one for all its snapshots.
	Estimator *estimate.Estimator
	// Keeper tags the IDs of stored provider state and checks the tags. nil is a
	// Node without the MAC key.
	Keeper *isolation.Keeper
	// Budget is limits.maxBufferedBytes.
	Budget *body.Budget
	// Random makes the IDs of answers whose provider gives none, and the cache
	// keys of requests without a principal.
	Random io.Reader
	// Limits are those of the Gateway.
	Limits modelcall.Limits
	// Accounts makes the calls that Policies declare.
	Accounts modelcall.Accounts
	// Created is since when the model list of the façade says that its models are
	// there.
	Created time.Time
	// Started takes each attempt as it begins, with what is about to be sent, and
	// Ended when it is over and settled: span is open in both, and ends right after
	// Ended. more says that another attempt follows, which tells the last one of a
	// call without an answer apart. Report hears what becomes of the candidates. The
	// three are the one place from which a Node reports the calls of its AI Routes,
	// and nil reports nothing.
	Started func(c *modelcall.Call, a *modelcall.Attempt, span emit.Span, sent *dialect.Call)
	Ended   func(c *modelcall.Call, a *modelcall.Attempt, span emit.Span, more bool)
	Report  modelcall.Report
}

// Upstream is an ai Upstream with all that a call of one of its candidates needs.
type Upstream struct {
	*modelcall.Upstream
	// Timeout is spec.timeout: how long a request may wait for its response header,
	// over all candidates and their retries. 0 leaves that to the Route.
	Timeout time.Duration
	// Targets says of each candidate how it is called.
	Targets map[*modelcall.Candidate]*Target
	// Routers holds the routing of each model. One that has none goes through its
	// candidates in the order of the Bundle (Listed).
	Routers map[*modelcall.Model]modelcall.Router
}

// Target is how a candidate is called.
type Target struct {
	// Runtime makes its attempts. Each candidate has a runtime of its own, with its
	// own connections, health and circuit breaker, since retries and circuitBreaker
	// of the Upstream apply per candidate.
	Runtime Runtime
	// Credential authenticates the Node to the provider.
	Credential Credential
	// Base is the base URL of the provider.
	Base *url.URL
}

// Runtime is the runtime of one candidate, an *upstream.Upstream.
type Runtime interface {
	// Leg makes the attempts of one leg.
	Leg(ctx context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error)
	// Open reports whether the circuit breaker lets nothing through.
	Open() bool
}

// Credential is what an AIProvider authenticates a Node by, a
// *credential.Credential.
type Credential interface {
	// Attach puts the credential on r, the request as it is about to go out, and
	// takes every other one off.
	Attach(ctx context.Context, r *http.Request) error
}

// Options is what the Policies of a Route ask of its model calls, which the
// snapshot compiler knows before the first request.
type Options struct {
	// Budgeted reports an ai.token-budget Policy, which reserves E and C of every
	// request.
	Budgeted bool
	// Estimated reports an expression of the Route or of one of its Policies that
	// reads ai.estimatedInputTokens.
	Estimated bool
	// Isolated reports an auth-class Policy, which tells apart the callers of one
	// provider account (docs/architecture/06-ai-llm-gateway.md "Shared provider
	// accounts").
	Isolated bool
	// HoldStreams has the Node hold a stream to its last event, because a Policy
	// reads it whole in onResponse, and HoldDocuments any other answer.
	HoldStreams, HoldDocuments bool
	// Chunks reports an onChunk Policy, for whom the events of a stream say which
	// texts end with them.
	Chunks bool
}

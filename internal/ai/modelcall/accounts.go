// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"context"
	"errors"
	"iter"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
)

// Accounts makes the calls of a provider account that a Policy declares, beside
// the attempts of the request: the declared remote calls of ai.guardrail and
// ai.semantic-cache. The Node implements it for the accounts that the Policies
// of a Route name, with the credential and the base URL of each. A Policy calls it
// through Calls.Moderate and Calls.Embed, which keep the records.
//
// Each call runs within its timeout, takes what it holds from the budget of x and
// gives it back but for the vectors, which are the caller's: four bytes for each
// dimension of each text, which one that asks for many reserves itself. It returns the
// attempt that it made, which has failed where the provider could not be reached, and
// nil where it has not come to one: without a text, or without the memory for it. Its
// errors are those of Calls.Moderate. Any number of requests call one Accounts at once.
type Accounts interface {
	Moderate(ctx context.Context, x filter.Exchange, m Moderation) (flagged bool, attempt *usage.Attempt, err error)
	Embed(ctx context.Context, x filter.Exchange, e Embedding) (vectors [][]float32, attempt *usage.Attempt, err error)
}

// Moderation is one call of the moderation endpoint of an account.
type Moderation struct {
	// Provider is the metadata.name of an AIProvider, whose dialect has the
	// operation (provider.Moderates), and Model the model that it moderates with,
	// "" for the one that the provider chooses.
	Provider, Model string
	// Timeout ends the call, the wait for a connection included.
	Timeout time.Duration
	// Texts are the texts of one Phase, sent together. The provider flags them all
	// or none: which one it was is not said. Each is valid until the next, and
	// whoever makes the call may go through them more than once.
	Texts iter.Seq[[]byte]
	// Settled is that of Embedding.
	Settled func(a *usage.Attempt)
}

// Embedding is one call of the embeddings endpoint of an account.
type Embedding struct {
	// Provider is the metadata.name of an AIProvider, whose dialect has the
	// operation (provider.Embeds), and Model the model to embed with.
	Provider, Model string
	// Dimensions is the length of each vector. An answer with another one is an
	// error.
	Dimensions int64
	// Timeout ends the call, the wait for a connection included.
	Timeout time.Duration
	// Texts are at most 2,048 texts, none of them empty. Each is embedded whole or
	// not at all (ErrTooLong).
	Texts []string
	// Settled, when not nil, gets the attempt once it has ended, as the usage record
	// has it, so that the Policy counts it (emit.AICallMetrics.Settle). A call that
	// has sent nothing has none. Calls.Moderate and Calls.Embed see to it, and not
	// the Accounts.
	Settled func(a *usage.Attempt)
}

// ErrTooLong is what the error of a call matches where the provider says that a text
// is longer than its model reads. No other try helps, and it is no fault of the
// account.
var ErrTooLong = errors.New("modelcall: a text is longer than the model reads")

// errNoAccounts reports a request whose Calls have no Accounts.
var errNoAccounts = errcode.Wrap("RZ-AI-014", errors.New("modelcall: the Route calls no provider account beside its attempts"))

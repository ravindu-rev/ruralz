// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import "math"

// The messages for what is past a Budget: a request that multiplies what it
// holds, a result that no client may get, and one that is made of too much.
const (
	messageTooLarge        = "the request takes more memory than one may once each fragment and variable stands wherever it is named"
	messageResultTooLarge  = "the result of the operation is larger than a response may be"
	messageEventTooLarge   = "the result of the operation is larger than one message to a client may be"
	messageAnswersTooLarge = "the operation takes more from the subgraphs than one result may be made of"
)

// decodedTimes is how many times the bound of a text is that of what it
// becomes in memory (target), for the body of a request, for an answer and for
// every other text that is decoded.
const decodedTimes = 4

// budgetStep is how many bytes a Budget reserves at a time, so that writing a
// name is no reservation of its own.
const budgetStep = 32 << 10

// Memory holds bytes for one request in the buffer budget of the Node, which
// bounds what all requests have at a time. One goroutine at a time asks it for
// some, and not always the same one.
type Memory interface {
	// Reserve holds n bytes more, or returns why there are none.
	Reserve(n int64) error
	// Release gives n of them back.
	Release(n int64)
}

// Budget is the memory that one request may take beside its own bytes. There
// is one for what the request becomes in federation mode
// (docs/architecture/07-multi-protocol.md "What a request becomes"), and
// another for the result of its operation, which is held until it is whole
// (docs/architecture/07-multi-protocol.md "Results").
//
// A short document can ask for far more than it holds, by a list that names
// one variable a thousand times or by fragments that spread each other, and no
// other limit counts bytes. So what Ruralz writes for a request is taken from
// its Budget before it is written: the variables with each value in its place,
// the operation with each fragment in its own, the answer to __schema and
// __type, and the requests to the subgraphs.
//
// What was taken is given back all at once, by Free. A Budget is for one
// request, and one goroutine at a time uses it and those that it has made.
type Budget struct {
	most, used int64
	// held is what the Memory has for b and for those that it has made.
	held *held
	// past refuses what there is no room for.
	past Error
}

// held is what a Memory has for budgets that belong together.
type held struct {
	memory Memory
	// used is what all of them have taken, and bytes what is reserved for that.
	used, bytes int64
}

// BudgetBytes returns how many bytes a request may become on a Gateway whose
// limits.maxRequestBodyBytes is body: four times as many, the bound that the
// values of a decoded body have too.
func BudgetBytes(body int64) int64 {
	if body > math.MaxInt64/decodedTimes {
		return math.MaxInt64
	}
	return decodedTimes * body
}

func newBudget(most int64, m Memory, code, message string) *Budget {
	return &Budget{most: most, held: &held{memory: m}, past: Error{Code: code, Message: message}}
}

// NewBudget returns a budget of most bytes for what a request becomes, which
// is refused with CodeTooLarge past them. Unless it is nil, m holds the bytes
// before the first of them are used, in steps; its error ends the work on the
// request.
func NewBudget(most int64, m Memory) *Budget {
	return newBudget(most, m, CodeTooLarge, messageTooLarge)
}

// NewResultBudget returns one for the result of an operation that goes out as
// a response, whose bound is limits.maxResponseBodyBytes. A larger result ends
// the operation with CodeResult.
func NewResultBudget(most int64, m Memory) *Budget {
	return newBudget(most, m, CodeResult, messageResultTooLarge)
}

// NewEventBudget returns one for the results that go out one by one, the
// events of a subscription and each result on a session, whose bound is
// limits.maxChunkBytes. A larger one ends the operation with CodeChunk.
func NewEventBudget(most int64, m Memory) *Budget {
	return newBudget(most, m, CodeChunk, messageEventTooLarge)
}

// Answers returns the budget for the texts that the result b is for is made of,
// the answers of subgraphs. Together they may have as many bytes as the result
// itself. So many of these as event says are those of an event, and whoever has
// that holds the memory for it: where they are more than all, there is no room
// for even 0 bytes.
func (b *Budget) Answers(event int64) *Budget {
	return b.beside(b.most - event)
}

// Values returns the budget for what these texts become in memory on the way to
// the result: four times as many bytes as the result may have, as for any body
// that is decoded.
func (b *Budget) Values() *Budget {
	return b.beside(BudgetBytes(b.most))
}

// beside returns a budget of most bytes with the memory and the code of b.
func (b *Budget) beside(most int64) *Budget {
	return &Budget{most: most, held: b.held, past: Error{Code: b.past.Code, Message: messageAnswersTooLarge}}
}

// Take takes n bytes, which are written after it returns nil. Its error is an
// *Error with the code of the budget when that has fewer left, and the error
// of its Memory as it is.
func (b *Budget) Take(n int64) error {
	if n > b.most-b.used {
		past := b.past
		return &past
	}
	h := b.held
	if spare := h.bytes - h.used; h.memory != nil && n > spare {
		// At most what b still has room for, and n is no more than that.
		step := max(n, min(spare+budgetStep, b.most-b.used)) - spare
		if err := h.memory.Reserve(step); err != nil {
			return err
		}
		h.bytes += step
	}
	h.used += n
	b.used += n
	return nil
}

// Used returns how many bytes are taken.
func (b *Budget) Used() int64 { return b.used }

// Free gives back all that was taken from b, once nothing that was written for
// it is in use. The budget is as it was at first then.
func (b *Budget) Free() {
	h := b.held
	h.used -= b.used
	b.used = 0
	if h.bytes > h.used {
		h.memory.Release(h.bytes - h.used)
		h.bytes = h.used
	}
}

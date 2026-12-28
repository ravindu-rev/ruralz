// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the memory of the calls that a Policy makes of an account beside the attempts
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").

// inside is the transport of an account whose provider answers in process. look is called
// wherever the Node is at work on the call.
type inside struct {
	says reply
	look func()
}

// RoundTrip implements http.RoundTripper. The request goes out as net/http sends it to an
// HTTP/2 server that takes the longest frames, through a buffer of up to 512 KiB.
func (p *inside) RoundTrip(r *http.Request) (*http.Response, error) {
	p.look()
	buffer := make([]byte, min(r.ContentLength+1, 512<<10))
	_, _ = io.CopyBuffer(struct{ io.Writer }{io.Discard}, struct{ io.Reader }{r.Body}, buffer)
	p.look()
	_ = r.Body.Close()
	runtime.KeepAlive(buffer)
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: p.says.status, Header: http.Header{"Content-Type": {"application/json"}}, ContentLength: -1,
		Body: &insideBody{saying: saying{p.says.body, io.EOF}, ctx: r.Context, look: p.look},
	}, nil
}

// insideBody is the body of an answer that ends with its request.
type insideBody struct {
	saying
	ctx  func() context.Context
	look func()
}

// Read implements io.Reader.
func (h *insideBody) Read(b []byte) (int, error) {
	h.look()
	if err := h.ctx().Err(); err != nil {
		return 0, err
	}
	return h.saying.Read(b)
}

// accountLoad is a call that a Policy makes of an account, and what its provider says.
type accountLoad struct {
	name    string
	dialect v1alpha1.AIDialect
	texts   []string
	// dimensions is the length of the vectors that the call is for, 0 for a moderation.
	dimensions int64
	says       string
	// status is that of an answer that is none, and fails the end of the error of a call
	// that gets one, which is no fault of the Node.
	status int
	fails  string
}

// accountLoads returns the calls that take the most memory for what they are.
func accountLoads() []accountLoad {
	const openai, mistral, gemini, ollama = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral, v1alpha1.AIDialectGemini, v1alpha1.AIDialectOllama
	long, control, words := []string{strings.Repeat("a word ", longText/7)}, []string{strings.Repeat("\x01", longText)}, slices.Repeat([]string{"a"}, 2000)
	results := func(n int) string {
		return `{"id":"m1","model":"m","results":[` + list(n, always(`{"flagged":false,"categories":{"hate":false,"violence":false},"category_scores":{"hate":0.01,"violence":0.02}}`)) + `]}`
	}
	vectors := func(n, dimensions int) string {
		numbers := list(dimensions, always("0.25"))
		return `{"object":"list","data":[` + list(n, func(i int) string {
			return `{"object":"embedding","index":` + strconv.Itoa(i) + `,"embedding":[` + numbers + `]}`
		}) + `],"model":"m","usage":{"prompt_tokens":2,"total_tokens":2}}`
	}
	const undocumented, tooLong = "its answer is not what its API documents", "its answer is longer than limits.maxResponseBodyBytes allows"
	failed := strings.Repeat("no ", longText)
	return []accountLoad{
		{name: "a moderation of a long text", dialect: openai, texts: long, says: results(1)},
		{name: "a moderation of control characters", dialect: openai, texts: control, says: results(1)},
		{name: "a moderation of many texts", dialect: openai, texts: words, says: results(len(words))},
		{name: "a moderation of many texts by another API", dialect: mistral, texts: words, says: results(len(words))},
		{name: "a moderation with a long answer", dialect: openai, texts: long, says: strings.TrimSuffix(results(1), "}") + `,"x":[` + list(200_000, always("0")) + `]}`},
		{name: "a moderation with a fault in the last byte", dialect: openai, texts: words, says: strings.TrimSuffix(results(len(words)), "}") + "]", fails: undocumented},
		{name: "a moderation with a result too few", dialect: openai, texts: words, says: results(len(words) - 1), fails: undocumented},
		{name: "a moderation that is too long", dialect: openai, texts: long, says: results(40_000), fails: tooLong},
		{name: "a moderation that fails", dialect: openai, texts: long, says: failed, status: http.StatusBadRequest, fails: "it answered with the status 400"},

		{name: "the vector of a long text", dialect: openai, texts: long, dimensions: 1536, says: vectors(1, 1536)},
		{name: "the vector of control characters", dialect: openai, texts: control, dimensions: 1536, says: vectors(1, 1536)},
		{name: "a long vector", dialect: openai, texts: []string{"a"}, dimensions: 200_000, says: vectors(1, 200_000)},
		{name: "a long vector of another API", dialect: gemini, texts: []string{"a"}, dimensions: 200_000, says: `{"embeddings":[{"values":[` + list(200_000, always("1")) + `]}]}`},
		{name: "many vectors", dialect: openai, texts: words, dimensions: 64, says: vectors(len(words), 64)},
		{name: "many short vectors", dialect: ollama, texts: words, dimensions: 1, says: `{"model":"m","embeddings":[` + list(len(words), always("[0.25]")) + `],"prompt_eval_count":2}`},
		{name: "vectors with a fault in the last byte", dialect: openai, texts: words, dimensions: 64, says: strings.TrimSuffix(vectors(len(words), 64), "}") + "]", fails: undocumented},
		{name: "a vector too few", dialect: openai, texts: words, dimensions: 64, says: vectors(len(words)-1, 64), fails: undocumented},
		{name: "vectors of another length", dialect: openai, texts: words, dimensions: 64, says: vectors(len(words), 65), fails: "its vectors have 65 dimensions and not 64"},
		{name: "vectors that are too long", dialect: openai, texts: words, dimensions: 1000, says: vectors(len(words), 1000), fails: tooLong},
		{name: "vectors that fail", dialect: openai, texts: long, dimensions: 64, says: failed, status: http.StatusInternalServerError, fails: "it answered with the status 500"},
	}
}

// accountsOf returns the Accounts of the provider of c, which answers in process and
// calls look, on a Node with a budget that a gauge watches.
func accountsOf(t *testing.T, c *accountLoad, look func()) (*measured, *Accounts) {
	t.Helper()
	m := newRig(t).over(256 << 20)
	m.env.Limits = modelcall.Limits{RequestBody: 4 << 20, ResponseBody: 4 << 20, Chunk: 1 << 20}
	m.provider("acme", c.dialect)
	a := m.accounts("127.0.0.1", "acme")
	says := reply{status: http.StatusOK, body: c.says}
	if c.status != 0 {
		says.status = c.status
	}
	a.of["acme"].Client = &http.Client{Transport: &inside{says: says, look: look}}
	return m, a
}

// call makes the call c for x as a Policy does: the vectors are its own, and it has their
// memory before it asks for them. look is called while they are there.
func (c *accountLoad) call(ctx context.Context, a *Accounts, x filter.Exchange, look func()) error {
	if c.dimensions == 0 {
		_, _, err := a.Moderate(ctx, x, modelcall.Moderation{Provider: "acme", Model: "m", Timeout: time.Second, Texts: func(yield func([]byte) bool) {
			for _, text := range c.texts {
				// A Policy has its texts as bytes, and these are but one or two of the test.
				if !yield([]byte(text)) {
					return
				}
			}
		}})
		return err
	}
	own := jsonval.ListSize[[]float32](len(c.texts)) + jsonval.AllocSize(4*c.dimensions*int64(len(c.texts)), false)
	if err := x.Reserve(own); err != nil {
		return err
	}
	defer x.Release(own)
	vectors, _, err := a.Embed(ctx, x, modelcall.Embedding{Provider: "acme", Model: "m", Dimensions: c.dimensions, Timeout: time.Second, Texts: c.texts})
	look()
	if err == nil && len(vectors) != len(c.texts) {
		return errors.New("not as many vectors as texts")
	}
	return err
}

// ends reports whether err is how the call c ends where there is enough memory.
func (c *accountLoad) ends(err error) bool {
	if c.fails == "" {
		return err == nil
	}
	return err != nil && strings.HasSuffix(err.Error(), c.fails)
}

// TestAccountReservesFirst covers the calls that a Policy makes of an account: the heap is
// never above what the budget gave out for one but for the few KiB of a request, and all
// of it has gone back in the end.
func TestAccountReservesFirst(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what small allocations take")
	}
	// What a call takes that does not grow with its texts and its answer.
	const ofACall = 8 << 10
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, c := range accountLoads() {
		t.Run(c.name, func(t *testing.T) {
			var (
				look = func() {}
				heap *allocs.Heap
			)
			m, a := accountsOf(t, &c, func() { look() })
			x := m.exchange()
			// The first time leaves what is made once.
			if err := c.call(t.Context(), a, x, look); !c.ends(err) {
				t.Fatalf("the call ends with %v, want %q", err, c.fails)
			}
			x.Budget.Peak, m.gauge.Peak = 0, 0
			heap = allocs.Watch()
			look = func() { heap.Measure(x.Budget.Reserved + m.gauge.Reserved) }
			x.Budget.Full = func(int64) bool {
				look()
				return false
			}
			if err := c.call(t.Context(), a, x, look); !c.ends(err) {
				t.Errorf("the call ends with %v, want %q", err, c.fails)
			}
			look()
			t.Logf("%8d over, %9d and %9d reserved at most", heap.Over, x.Budget.Peak, m.gauge.Peak)
			if heap.Over > ofACall {
				t.Errorf("the heap was %d bytes above what was reserved, %d bytes for the request and %d for the answer at most", heap.Over, x.Budget.Peak, m.gauge.Peak)
			}
			if n := x.Budget.Reserved + m.budget.Used(); n != 0 {
				t.Errorf("%d bytes stay reserved", n)
			}
		})
	}
}

// TestAccountWithoutMemory covers the same calls on a Node that runs out of memory anywhere
// on the way, for the request or for the answer: the call ends with filter.ErrBudget, whose
// Policy goes by its failureMode, and nothing stays reserved. That is so too where its
// client goes away meanwhile.
func TestAccountWithoutMemory(t *testing.T) {
	for _, c := range accountLoads() {
		t.Run(c.name, func(t *testing.T) {
			m, a := accountsOf(t, &c, func() {})
			x := m.exchange()
			check := func(what string, err error, how error) (refused bool) {
				t.Helper()
				if refused = errors.Is(err, how); !refused && !c.ends(err) {
					t.Errorf("%s the call ends with %v, want %v or %q", what, err, how, c.fails)
				}
				if n := x.Budget.Reserved + m.budget.Used(); n != 0 {
					t.Errorf("%s %d bytes stay reserved behind a call that ends with %v", what, n, err)
				}
				return refused
			}
			refused := 0
			for after, more := 1, true; more && !t.Failed(); after += 1 + after/8 {
				x.Budget.Calls, x.Budget.After = 0, after
				more = check("with the reservation behind "+strconv.Itoa(after)+" refused", c.call(t.Context(), a, x, func() {}), filter.ErrBudget)
				if more {
					refused++
				}
			}
			x.Budget.After = 0
			// Gates have three quarters of a budget at most.
			for room, more := int64(0), true; more && !t.Failed(); room += 1 + room/4 {
				m.budget.SetTotal((room*4 + 2) / 3 * body.Increment)
				more = check("with room for an answer of "+strconv.FormatInt(room*body.Increment, 10)+" bytes", c.call(t.Context(), a, x, func() {}), filter.ErrBudget)
				if more {
					refused++
				}
			}
			m.budget.SetTotal(256 << 20)
			if refused == 0 {
				t.Error("no call is refused for want of memory")
			}
			for at, more := 1, true; more && !t.Failed(); at += 1 + at/4 {
				ctx, end := context.WithCancel(t.Context())
				looks := 0
				a.of["acme"].Client.Transport.(*inside).look = func() {
					if looks++; looks == at {
						end()
					}
				}
				more = check("with a client that leaves at "+strconv.Itoa(at), c.call(ctx, a, x, func() {}), context.Canceled)
				end()
			}
		})
	}
}

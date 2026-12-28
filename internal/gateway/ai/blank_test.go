// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// late is an answer whose pieces come a second apart.
type late struct {
	clk    *clocktest.Fake
	pieces []string
}

// Read implements io.Reader.
func (l *late) Read(b []byte) (int, error) {
	if len(l.pieces) == 0 {
		return 0, io.EOF
	}
	l.clk.Advance(time.Second)
	n := copy(b, l.pieces[0])
	l.pieces = l.pieces[1:]
	return n, nil
}

// Close implements io.Closer.
func (*late) Close() error { return nil }

// TestBlankLinesAreNoContent: the first content of a document comes with the document,
// and not with the blank lines that a provider sends while its model works.
func TestBlankLinesAreNoContent(t *testing.T) {
	const answered = `{"choices":[]}`
	for _, tc := range []struct {
		name   string
		pieces []string
		want   time.Duration
	}{
		{"at once", []string{answered}, time.Second},
		{"behind blank lines", []string{"\n", "\r\n", " \t", answered}, 4 * time.Second},
		{"in the piece of a blank line", []string{"\n", "\n" + answered}, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clocktest.New(epoch())
			whole := &stamped{r: &late{clk, slices.Clone(tc.pieces)}, clock: clk}
			if _, err := io.ReadAll(whole); err != nil || whole.first.Sub(epoch()) != tc.want {
				t.Errorf("translated: the first content came after %v, %v, want %v", whole.first.Sub(epoch()), err, tc.want)
			}
			clk = clocktest.New(epoch())
			var memory body.Account
			memory.Bind(body.NewBudget(1<<20, nil), body.Gate, 0)
			s := &scanned{
				clock: clk, memory: &memory, raw: &late{clk, slices.Clone(tc.pieces)}, off: func() bool { return false },
				scan: dialect.NewScanner(dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat}, dialect.AnswerOptions{}),
			}
			defer func() { _ = s.Close() }()
			if s.start(1 << 20); s.over != nil || s.first.Sub(epoch()) != tc.want {
				t.Errorf("passed through: the first content came after %v, %v, want %v", s.first.Sub(epoch()), s.over, tc.want)
			}
		})
	}
}

// TestBlankLinesCommitNothing: a provider that has sent nothing but blank lines can
// still fail before commit, and the client gets the document without them.
func TestBlankLinesCommitNothing(t *testing.T) {
	const answered = `{"id":"c-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`
	writes := [][]byte{[]byte("\n"), []byte("\r\n"), []byte(answered)}
	for _, native := range []v1alpha1.AIDialect{"", v1alpha1.AIDialectOpenAI} {
		for _, tc := range []struct {
			name   string
			answer mockai.Answer
			want   []string
		}{
			{"cut behind them", mockai.Answer{Fault: &mockai.Fault{At: mockai.AfterPiece(2), Kind: mockai.Cut}}, []string{"acme", "second"}},
			{"ended behind them", mockai.Answer{Raw: &mockai.Raw{Writes: writes[:2]}}, []string{"acme", "second"}},
			{"without a length", mockai.Answer{}, []string{"acme"}},
			{"with a length", mockai.Answer{Header: http.Header{"Content-Length": {strconv.Itoa(3 + len(answered))}}}, []string{"acme"}},
		} {
			t.Run(string(native)+"/"+tc.name, func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", v1alpha1.AIDialectOpenAI)
				g.provider("second", v1alpha1.AIDialectOpenAI)
				a := tc.answer
				if a.Raw == nil {
					a.Raw = &mockai.Raw{Writes: writes}
				}
				if a.Header == nil {
					a.Header = http.Header{}
				}
				a.Header["Content-Type"] = []string{"application/json"}
				g.enqueue("acme", a)
				s := g.send(g.route(setup{native: native, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}}), request{body: chat("")})
				var asked []string
				for _, a := range s.calls.One().Attempts() {
					asked = append(asked, a.Candidate.Name)
				}
				if s.status() != http.StatusOK || s.code() != "" || !slices.Equal(asked, tc.want) {
					t.Errorf("answered %d %q by %v, want 200 by %v", s.status(), s.code(), asked, tc.want)
				}
				if n := s.u.Header.Get("Content-Length"); n != "" && n != strconv.Itoa(s.got.Len()) {
					t.Errorf("the length is %s, and %d bytes came", n, s.got.Len())
				}
			})
		}
	}
}

// TestBlankLinesWithoutEnd: a provider that goes on with blank lines ends its attempt
// all the same, at limits.maxResponseBodyBytes like an answer that is too long, or
// with the time of the attempt, behind which the next candidate is asked.
func TestBlankLinesWithoutEnd(t *testing.T) {
	const openai, anthropic = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic
	for _, way := range []struct {
		name            string
		native, dialect v1alpha1.AIDialect
		options         Options
		stream          bool
	}{
		{"that would pass", openai, openai, Options{}, false},
		{"that would get tags", openai, openai, Options{Isolated: true}, false},
		{"that a Policy reads", openai, openai, Options{HoldDocuments: true}, false},
		{"of the façade", "", openai, Options{}, false},
		{"translated", "", anthropic, Options{}, false},
		{"for a stream", "", openai, Options{}, true},
	} {
		blank := mockai.Answer{Raw: &mockai.Raw{Writes: slices.Repeat([][]byte{bytes.Repeat([]byte("\n"), 32<<10)}, 40)}, Header: http.Header{"Content-Type": {"application/json"}}}
		serve := func(t *testing.T) (*rig, *Route, request) {
			g := newRig(t)
			g.provider("acme", way.dialect)
			g.provider("second", way.dialect)
			r := g.route(setup{
				native: way.native, options: way.options, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")},
				spec: v1alpha1.UpstreamSpec{Retries: &v1alpha1.Retries{Attempts: ptr(int32(0)), PerTryTimeout: dur(5 * time.Second)}},
			})
			return g, r, request{body: chat(fmt.Sprintf(`"stream":%v`, way.stream)), principal: "user-1"}
		}
		t.Run("a document "+way.name+", more than the longest answer", func(t *testing.T) {
			g, r, q := serve(t)
			g.enqueue("acme", blank)
			if s := g.send(r, q); s.status() != http.StatusBadGateway || s.code() != "RZ-AI-013" || !slices.Equal(s.attempts(), []string{"acme oversized"}) {
				t.Errorf("answered %d %q after %v, want 502 RZ-AI-013", s.status(), s.code(), s.attempts())
			}
		})
		t.Run("a document "+way.name+", for longer than an attempt may take", func(t *testing.T) {
			g, r, q := serve(t)
			gate := mockai.NewGate()
			t.Cleanup(gate.Open)
			waits := blank
			waits.Holds = []mockai.Hold{{At: mockai.AfterPiece(2), Gate: gate}}
			g.enqueue("acme", waits)
			wait := g.beside(func(ctx context.Context) error {
				if err := gate.Wait(ctx, 1); err != nil {
					return err
				}
				g.clk.Advance(5 * time.Second)
				return nil
			})
			s := g.send(r, q)
			wait()
			if s.status() != http.StatusOK || s.code() != "" || !slices.Equal(s.attempts(), []string{"acme abandoned", "second reported"}) {
				t.Errorf("answered %d %q after %v, want the answer of the second", s.status(), s.code(), s.attempts())
			}
		})
	}
}

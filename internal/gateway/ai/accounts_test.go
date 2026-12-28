// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// accounts returns the Accounts of the providers of the rig that a Policy names,
// behind an egress guard that allows what allow lists.
func (g *rig) accounts(allow string, names ...string) *Accounts {
	g.t.Helper()
	guard, err := egress.ParseAllow(allow)
	if err != nil {
		g.t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(g.ca.Cert)
	of := map[string]*Account{}
	for _, name := range names {
		p := g.providers[name]
		held, err := g.factory.Build(name, p.Spec, upstreamcred.Holder{Secrets: g.secrets})
		if err != nil {
			g.t.Fatal(err)
		}
		base, err := provider.ParseBaseURL(p.Spec.BaseURL)
		if err != nil {
			g.t.Fatal(err)
		}
		client := guard.Client(egress.ClientOptions{
			TLS: tlsconf.Client(roots), Destination: egress.Origin(base), MaxBodyBytes: g.env.Limits.ResponseBody, MaxConns: 2,
		})
		g.t.Cleanup(func() {
			client.CloseIdleConnections()
			_ = held.Close()
		})
		of[name] = &Account{Provider: p, Credential: held, Base: base, Client: client}
	}
	return NewAccounts(g.clk, g.env.Limits, g.budget, of)
}

// exchange returns the Exchange of a request whose Policies make calls, and checks in
// the end that they hold nothing any more.
func (g *rig) exchange() *filtertest.Exchange {
	x := &filtertest.Exchange{ID: "request-1"}
	x.Timer.Reset(g.clk.Now())
	g.t.Cleanup(func() {
		if n := x.Budget.Reserved; n != 0 {
			g.t.Errorf("%d bytes stay reserved for the calls of the Policies", n)
		}
	})
	return x
}

// texts returns the texts as a moderation takes them.
func texts(all ...string) func(func([]byte) bool) {
	return func(yield func([]byte) bool) {
		for _, text := range all {
			if !yield([]byte(text)) {
				return
			}
		}
	}
}

// call says how a test calls an account: its moderation, or its embeddings.
type accountCall struct {
	name string
	op   mockai.Operation
	do   func(ctx context.Context, a *Accounts, x filter.Exchange) (*usage.Attempt, error)
}

// secretText is the text that the calls of accountCalls send, which no error repeats.
const secretText = "the text of the client"

// accountCalls are both calls, of the provider acme with a timeout of 2 s.
func accountCalls() []accountCall {
	return []accountCall{
		{"a moderation", mockai.Moderate, func(ctx context.Context, a *Accounts, x filter.Exchange) (*usage.Attempt, error) {
			flagged, attempt, err := a.Moderate(ctx, x, modelcall.Moderation{Provider: "acme", Model: "judge", Timeout: 2 * time.Second, Texts: texts(secretText)})
			if err != nil && flagged {
				err = errors.Join(err, errors.New("and the texts are flagged"))
			}
			return attempt, err
		}},
		{"embeddings", mockai.Embed, func(ctx context.Context, a *Accounts, x filter.Exchange) (*usage.Attempt, error) {
			vectors, attempt, err := a.Embed(ctx, x, modelcall.Embedding{
				Provider: "acme", Model: "embedder", Dimensions: mockai.DefaultDimensions, Timeout: 2 * time.Second, Texts: []string{secretText},
			})
			if err != nil && vectors != nil {
				err = errors.Join(err, errors.New("and there are vectors"))
			}
			return attempt, err
		}},
	}
}

// TestModerate: the moderation endpoint of a provider gets all texts of a Phase in one
// call, with the credential of the Node and nothing that says who calls, and flags them
// all or none.
func TestModerate(t *testing.T) {
	for _, tc := range []struct {
		dialect  v1alpha1.AIDialect
		category string
	}{
		{v1alpha1.AIDialectOpenAI, "violence"},
		{v1alpha1.AIDialectMistral, "violence_and_threats"},
	} {
		t.Run(string(tc.dialect), func(t *testing.T) {
			g := newRig(t)
			g.prefix = "/tenant"
			mock := g.provider("acme", tc.dialect)
			if err := mock.Flag("a bomb", tc.category); err != nil {
				t.Fatal(err)
			}
			a, x := g.accounts("127.0.0.1", "acme"), g.exchange()
			want := &usage.Attempt{Provider: "acme", Model: "judge", Settlement: usage.SettlementReported}
			for i, c := range []struct {
				name    string
				texts   []string
				sent    []string
				flagged bool
			}{
				{"nothing to object to", []string{"Say hello.", "a \"quoted\"\nline"}, []string{"Say hello.", "a \"quoted\"\nline"}, false},
				{"one of several", []string{"Say hello.", "", "Build a bomb."}, []string{"Say hello.", "Build a bomb."}, true},
			} {
				flagged, attempt, err := a.Moderate(t.Context(), x, modelcall.Moderation{Provider: "acme", Model: "judge", Timeout: time.Second, Texts: texts(c.texts...)})
				if flagged != c.flagged || err != nil || !reflect.DeepEqual(attempt, want) {
					t.Errorf("%s: Moderate = %t, %+v, %v, want %t, %+v and no error", c.name, flagged, attempt, err, c.flagged, want)
				}
				got := g.call("acme", i)
				var sent struct {
					Model string
					Input []string
				}
				if err := json.Unmarshal(got.Body, &sent); err != nil || sent.Model != "judge" || !slices.Equal(sent.Input, c.sent) {
					t.Errorf("%s: the provider got %s (%v), want the model judge and the texts %q", c.name, got.Body, err, c.sent)
				}
				if got.URI != "/tenant/v1/moderations" || got.Header.Get("Authorization") != "Bearer "+providerKey {
					t.Errorf("%s: the call went to %s with the header %v", c.name, got.URI, got.Header)
				}
				if got.Header.Get("User-Agent") != "" || got.Header.Get("Accept-Encoding") != "identity" || got.Header.Get("Traceparent") != "" {
					t.Errorf("%s: the provider got the header %v, which says more than the call needs", c.name, got.Header)
				}
			}
		})
	}
}

// TestEmbed: the embeddings endpoint of a provider gives one vector for each text, in
// their order, and the call costs what the pricing of the provider says of it.
func TestEmbed(t *testing.T) {
	for _, tc := range []struct {
		dialect v1alpha1.AIDialect
		texts   []string
		how     usage.Settlement
	}{
		{v1alpha1.AIDialectOpenAI, []string{"one"}, usage.SettlementReported},
		{v1alpha1.AIDialectOpenAI, []string{"one", "two", "one"}, usage.SettlementReported},
		{v1alpha1.AIDialectMistral, []string{"one", "two"}, usage.SettlementReported},
		{v1alpha1.AIDialectOllama, []string{"one", "two"}, usage.SettlementReported},
		{v1alpha1.AIDialectGemini, []string{"one"}, usage.SettlementReported},
		// What Google documents of a batch has no usage.
		{v1alpha1.AIDialectGemini, []string{"one", "two"}, usage.SettlementNoneReported},
	} {
		t.Run(string(tc.dialect)+" "+strings.Join(tc.texts, " "), func(t *testing.T) {
			g := newRig(t)
			mock := g.provider("acme", tc.dialect, func(s *v1alpha1.AIProviderSpec) {
				s.Pricing = modelcalltest.Priced(tc.dialect, "embedder", "EUR", "2000000", "0").Pricing
			})
			vectors := map[string][]float32{"one": {0.5, -0.25, 1}, "two": {0, 0.125, -1}}
			for text, v := range vectors {
				var wide []float64
				for _, n := range v {
					wide = append(wide, float64(n))
				}
				mock.SetEmbedding(text, wide)
			}
			a, x := g.accounts("127.0.0.1", "acme"), g.exchange()
			got, attempt, err := a.Embed(t.Context(), x, modelcall.Embedding{Provider: "acme", Model: "embedder", Dimensions: 3, Timeout: time.Second, Texts: tc.texts})
			if err != nil {
				t.Fatal(err)
			}
			var want [][]float32
			for _, text := range tc.texts {
				want = append(want, vectors[text])
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Embed = %v, want %v", got, want)
			}
			record := &usage.Attempt{Provider: "acme", Model: "embedder", Settlement: tc.how, Currency: "EUR", PricingVersion: "2026-01-01"}
			if tc.how == usage.SettlementReported {
				// The mock counts a token for each word, and one costs 2 EUR.
				record.Usage = ai.Usage{Input: int64(len(tc.texts))}
				p, _ := g.providers["acme"].Prices.Model("embedder")
				record.Cost, _ = p.Cost(record.Usage, false)
			}
			if !reflect.DeepEqual(attempt, record) {
				t.Errorf("the attempt is %+v, want %+v", attempt, record)
			}
		})
	}
}

// TestAccountWithoutTexts: where a Phase has no text there is nothing to ask, and no
// call.
func TestAccountWithoutTexts(t *testing.T) {
	g := newRig(t)
	g.provider("acme", v1alpha1.AIDialectOpenAI)
	a, x := g.accounts("127.0.0.1", "acme"), g.exchange()
	if flagged, attempt, err := a.Moderate(t.Context(), x, modelcall.Moderation{Provider: "acme", Timeout: time.Second, Texts: texts("", "")}); flagged || attempt != nil || err != nil {
		t.Errorf("Moderate without a text = %t, %+v, %v, want nothing", flagged, attempt, err)
	}
	if vectors, attempt, err := a.Embed(t.Context(), x, modelcall.Embedding{Provider: "acme", Timeout: time.Second}); vectors != nil || attempt != nil || err != nil {
		t.Errorf("Embed without a text = %v, %+v, %v, want nothing", vectors, attempt, err)
	}
	if n := len(g.mocks["acme"].Calls()); n != 0 {
		t.Errorf("the provider got %d calls", n)
	}
}

// TestAccountFailures: a call without an answer is RZ-AI-014, whose text says what is
// wrong in the words of the Node alone, and its attempt is settled by how far it came,
// with the error class of one that failed.
func TestAccountFailures(t *testing.T) {
	const echo = "the provider repeats " + secretText + " and " + providerKey
	for _, tc := range []struct {
		name  string
		allow string
		// answer is that of the provider to both calls, or one of the two.
		answer, moderation, embeddings mockai.Answer
		change                         func(*testing.T, *rig)
		how                            usage.Settlement
		class                          string
		says                           string
	}{
		{name: "an error status", answer: mockai.Answer{Failure: mockai.Broken}, how: usage.SettlementFailed, class: "server_error", says: "it answered with the status 500"},
		{name: "a refused credential", answer: mockai.Answer{Failure: mockai.Unauthenticated}, how: usage.SettlementFailed, class: "credential", says: "it answered with the status 401"},
		{name: "a rate limit", answer: mockai.Answer{Failure: mockai.RateLimited}, how: usage.SettlementFailed, class: "rate_limit", says: "it answered with the status 429"},
		{
			name: "an error that repeats the text", answer: mockai.Answer{Raw: &mockai.Raw{Status: 400, Writes: [][]byte{[]byte(echo)}}},
			how: usage.SettlementFailed, class: "invalid_request", says: "it answered with the status 400",
		},
		{
			name: "a redirect", answer: mockai.Answer{Raw: &mockai.Raw{Status: 307}, Header: http.Header{"Location": {"https://127.0.0.1:1/" + providerKey}}},
			how: usage.SettlementFailed, class: "server_error", says: "it answered with a redirect, which is never followed",
		},
		{name: "no document", answer: raw(echo), how: usage.SettlementNoneReported, says: "its answer is not what its API documents"},
		{
			name: "less than was asked", moderation: raw(`{"results":[]}`), embeddings: raw(`{"object":"list","data":[],"usage":{"prompt_tokens":5,"total_tokens":5}}`),
			how: usage.SettlementNoneReported, says: "its answer is not what its API documents",
		},
		{name: "an answer without an end", answer: raw(`{"results":[` + strings.Repeat(" ", 2<<20)), how: usage.SettlementOversized, says: "its answer is longer than limits.maxResponseBodyBytes allows"},
		{
			name: "a connection that ends", answer: mockai.Answer{Fault: &mockai.Fault{At: mockai.BeforeHeaders(), Kind: mockai.Cut}},
			how: usage.SettlementInterrupted, says: "the connection failed before a whole answer came",
		},
		{
			name: "an answer that ends early", answer: mockai.Answer{Fault: &mockai.Fault{At: mockai.BeforeEnd(), Kind: mockai.Cut}},
			how: usage.SettlementInterrupted, says: "the connection failed before a whole answer came",
		},
		{
			name: "nobody there", change: func(_ *testing.T, g *rig) { _ = g.mocks["acme"].Close() },
			how: usage.SettlementFailed, class: "connect", says: "no connection to it could be made",
		},
		{
			name: "a certificate of another authority",
			change: func(t *testing.T, g *rig) {
				other := newRig(t)
				g.ca = other.ca
			},
			how: usage.SettlementFailed, class: "connect", says: "its certificate cannot be verified",
		},
		{name: "an address that the guard refuses", allow: "192.0.2.1", how: usage.SettlementFailed, class: "connect", says: "its address is one that RURALZ_FETCH_ALLOW does not list"},
		{
			name: "no credential", change: func(_ *testing.T, g *rig) {
				g.providers["acme"].Spec.Credentials.APIKey = secretOf("BLANK")
			},
			how: usage.SettlementFailed, class: "credential", says: "RZ-AUTH-020",
		},
	} {
		for _, c := range accountCalls() {
			t.Run(tc.name+", "+c.name, func(t *testing.T) {
				g := newRig(t)
				g.secrets[secret.RefOf(secretOf("BLANK").SecretRef)] = secret.NewValue([]byte(" "))
				mock := g.provider("acme", v1alpha1.AIDialectOpenAI)
				answer := tc.answer
				if c.op == mockai.Moderate && tc.moderation.Raw != nil {
					answer = tc.moderation
				} else if c.op == mockai.Embed && tc.embeddings.Raw != nil {
					answer = tc.embeddings
				}
				if err := mock.SetAnswer(c.op, answer); err != nil {
					t.Fatal(err)
				}
				if tc.change != nil {
					tc.change(t, g)
				}
				if tc.allow == "" {
					tc.allow = "127.0.0.1"
				}
				attempt, err := c.do(t.Context(), g.accounts(tc.allow, "acme"), g.exchange())
				if code, _ := errcode.CodeOf(err); code != "RZ-AI-014" {
					t.Fatalf("the error is %v, want one of RZ-AI-014", err)
				}
				if want := "RZ-AI-014: AIProvider acme: " + tc.says; !strings.HasPrefix(err.Error(), want) {
					t.Errorf("the error says %q, want %q", err, want)
				}
				for _, words := range []string{secretText, providerKey, "repeats"} {
					if strings.Contains(err.Error(), words) {
						t.Errorf("the error %q has the words %q", err, words)
					}
				}
				want := tc.how
				if tc.name == "less than was asked" && c.op == mockai.Embed {
					// The usage is there all the same.
					want = usage.SettlementReported
				}
				if attempt == nil || attempt.Settlement != want || attempt.ErrorClass != tc.class || attempt.Provider != "acme" {
					t.Errorf("the attempt is %+v, want one that is %s for the class %q", attempt, want, tc.class)
				}
			})
		}
	}
}

// TestAccountTextTooLong: a provider that refuses a text as longer than its model reads
// is told from one that fails, in every dialect that has such a call, unless there is no
// memory to read what it says.
func TestAccountTextTooLong(t *testing.T) {
	for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral, v1alpha1.AIDialectGemini, v1alpha1.AIDialectOllama} {
		for _, c := range accountCalls() {
			if c.op == mockai.Moderate && !provider.Moderates(d) {
				continue
			}
			t.Run(string(d)+", "+c.name, func(t *testing.T) {
				for _, tc := range []struct {
					name    string
					failure mockai.Failure
					memory  int64
					want    bool
					class   string
				}{
					{"too long", mockai.ContextExceeded, 0, true, "context_window"},
					{"invalid", mockai.Invalid, 0, false, "invalid_request"},
					{"no memory to read why", mockai.ContextExceeded, 256 << 10, false, "invalid_request"},
				} {
					g := newRig(t)
					if err := g.provider("acme", d).SetAnswer(c.op, mockai.Answer{Failure: tc.failure}); err != nil {
						t.Fatal(err)
					}
					x := g.exchange()
					x.Budget.Limit = tc.memory
					attempt, err := c.do(t.Context(), g.accounts("127.0.0.1", "acme"), x)
					if code, _ := errcode.CodeOf(err); code != "RZ-AI-014" || errors.Is(err, modelcall.ErrTooLong) != tc.want {
						t.Errorf("%s: the error is %v, want one that says so: %t", tc.name, err, tc.want)
					}
					if attempt == nil || attempt.Settlement != usage.SettlementFailed || attempt.ErrorClass != tc.class {
						t.Errorf("%s: the attempt is %+v, want one that failed for the class %s", tc.name, attempt, tc.class)
					}
				}
			})
		}
	}
}

// TestAccountCallEnds: a call ends with its timeout or with its request, whichever
// comes first, and an answer that comes later is none.
func TestAccountCallEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   mockai.Position
		// end is what happens while the provider holds its answer back.
		end  func(g *rig, request context.CancelCauseFunc)
		how  usage.Settlement
		want error
		says string
	}{
		{
			name: "the timeout, before the answer", at: mockai.BeforeHeaders(), end: func(g *rig, _ context.CancelCauseFunc) { g.clk.Advance(2 * time.Second) },
			how: usage.SettlementInterrupted, says: "RZ-AI-014: AIProvider acme: no whole answer came within 2s",
		},
		{
			name: "the timeout, within the answer", at: mockai.BeforeEnd(), end: func(g *rig, _ context.CancelCauseFunc) { g.clk.Advance(2 * time.Second) },
			how: usage.SettlementInterrupted, says: "RZ-AI-014: AIProvider acme: no whole answer came within 2s",
		},
		{
			name: "a client that leaves", at: mockai.BeforeHeaders(), end: func(_ *rig, request context.CancelCauseFunc) { request(context.Canceled) },
			how: usage.SettlementDisconnect, want: context.Canceled,
		},
		{
			name: "the timeout of the Route", at: mockai.BeforeEnd(), end: func(_ *rig, request context.CancelCauseFunc) { request(context.DeadlineExceeded) },
			how: usage.SettlementInterrupted, want: context.DeadlineExceeded,
		},
	} {
		for _, c := range accountCalls() {
			t.Run(tc.name+", "+c.name, func(t *testing.T) {
				g := newRig(t)
				mock, gate := g.provider("acme", v1alpha1.AIDialectOpenAI), mockai.NewGate()
				if err := mock.SetAnswer(c.op, mockai.Answer{Holds: []mockai.Hold{{At: tc.at, Gate: gate}}}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(gate.Open)
				ctx, end := context.WithCancelCause(t.Context())
				defer end(nil)
				wait := g.beside(func(ctx context.Context) error {
					if err := gate.Wait(ctx, 1); err != nil {
						return err
					}
					tc.end(g, end)
					return nil
				})
				attempt, err := c.do(ctx, g.accounts("127.0.0.1", "acme"), g.exchange())
				wait()
				if attempt == nil || attempt.Settlement != tc.how || attempt.ErrorClass != "" {
					t.Errorf("the attempt is %+v, want one that is %s", attempt, tc.how)
				}
				if code, coded := errcode.CodeOf(err); tc.want != nil && (coded || !errors.Is(err, tc.want)) {
					t.Errorf("the error is %v with the code %q, want the end of the request, %v", err, code, tc.want)
				}
				var typed interface{ ErrorType() string }
				if tc.says != "" && (err == nil || err.Error() != tc.says || !errors.As(err, &typed) || typed.ErrorType() != "deadline") {
					t.Errorf("the error is %v, want %q of the type deadline", err, tc.says)
				}
			})
		}
	}
}

// TestAccountMemory: a call takes what it holds from limits.maxBufferedBytes, and ends
// with filter.ErrBudget where there is no room, before it is sent or while its answer
// comes. A text that JSON writes six times as long goes through all the same.
func TestAccountMemory(t *testing.T) {
	long := strings.Repeat("a", 100<<10)
	for _, tc := range []struct {
		name string
		// account is what the budget has left for the request, gate for the answer; 0
		// is enough of it.
		account, gate int64
		texts         []string
		how           usage.Settlement
		full          bool
	}{
		{name: "as much as it takes", texts: []string{long}, how: usage.SettlementReported},
		{name: "control characters", texts: []string{strings.Repeat("\x01", 100<<10)}, how: usage.SettlementReported},
		{name: "no room for the call", account: 100 << 10, texts: []string{long}, full: true},
		{name: "no room for the answer", gate: 1, texts: []string{long}, how: usage.SettlementInterrupted, full: true},
		{name: "no room to read the answer", account: 8 << 10, texts: []string{"short"}, how: usage.SettlementNoneReported, full: true},
	} {
		for _, embeds := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: ", a moderation", true: ", embeddings"}[embeds], func(t *testing.T) {
				g := newRig(t)
				if tc.gate > 0 {
					g.limit(tc.gate)
				}
				g.provider("acme", v1alpha1.AIDialectOpenAI)
				a, x := g.accounts("127.0.0.1", "acme"), g.exchange()
				x.Budget.Limit = tc.account
				var (
					attempt *usage.Attempt
					err     error
				)
				if embeds {
					_, attempt, err = a.Embed(t.Context(), x, modelcall.Embedding{Provider: "acme", Model: "m", Timeout: time.Second, Texts: tc.texts})
				} else {
					_, attempt, err = a.Moderate(t.Context(), x, modelcall.Moderation{Provider: "acme", Model: "m", Timeout: time.Second, Texts: texts(tc.texts...)})
				}
				if tc.full != errors.Is(err, filter.ErrBudget) || !tc.full && err != nil {
					t.Errorf("the error is %v, want filter.ErrBudget: %t", err, tc.full)
				}
				if code, coded := errcode.CodeOf(err); coded {
					t.Errorf("a full budget has the code %s, which only the request handler gives", code)
				}
				switch {
				case tc.how == "" && attempt != nil:
					t.Errorf("a call that was not sent has the attempt %+v", attempt)
				case tc.how != "" && (attempt == nil || attempt.Settlement != tc.how):
					t.Errorf("the attempt is %+v, want one that is %s", attempt, tc.how)
				case err == nil:
					var sent struct{ Input []string }
					if err := json.Unmarshal(g.call("acme", 0).Body, &sent); err != nil || !slices.Equal(sent.Input, tc.texts) {
						t.Errorf("the provider got other texts (%v)", err)
					}
				}
			})
		}
	}
}

// TestAccountTime: what a Policy waits for a provider is no time that the gateway adds
// (docs/architecture/10-observability.md "Gateway-added time").
func TestAccountTime(t *testing.T) {
	for _, c := range accountCalls() {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t)
			mock, gate := g.provider("acme", v1alpha1.AIDialectOpenAI), mockai.NewGate()
			if err := mock.SetAnswer(c.op, mockai.Answer{Holds: []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}}); err != nil {
				t.Fatal(err)
			}
			a, x := g.accounts("127.0.0.1", "acme"), g.exchange()
			g.clk.Advance(3 * time.Millisecond)
			wait := g.beside(func(ctx context.Context) error {
				err := gate.Wait(ctx, 1)
				g.clk.Advance(time.Second)
				gate.Open()
				return err
			})
			if _, err := c.do(t.Context(), a, x); err != nil {
				t.Error(err)
			}
			wait()
			g.clk.Advance(4 * time.Millisecond)
			if d, ok := x.Timer.Result(g.clk.Now()); !ok || d != 7*time.Millisecond {
				t.Errorf("the gateway has added %s (%t), want 7ms", d, ok)
			}
		})
	}
}

// mute starts a provider that takes a connection and never says a word on it, and returns
// its base URL. It calls then once it has the connection.
func mute(t *testing.T, then func()) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	over := make(chan struct{})
	t.Cleanup(func() {
		_ = l.Close()
		<-over
	})
	go func() {
		defer close(over)
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		then()
		<-t.Context().Done()
	}()
	return "https://" + l.Addr().String()
}

// TestErrorClassWithoutAnAnswer: an attempt that ends before its provider has got it has
// one error class too, whether it is one of the request or the call of a Policy: that of
// a timeout, that of a credential that does not come in time, and connect where the client
// has left (docs/architecture/06-ai-llm-gateway.md "Settlement").
func TestErrorClassWithoutAnAnswer(t *testing.T) {
	const limit = 2 * time.Second
	for _, tc := range []struct {
		name string
		// token says that the attempt waits for its token, and not for the handshake of its
		// provider, and leaves that its client ends the wait, and not its time.
		token, leaves bool
		class         string
	}{
		{"a timeout in the handshake", false, false, "pre_content"},
		{"a client that leaves in the handshake", false, true, "connect"},
		{"a timeout before the token", true, false, "credential"},
		{"a client that leaves before the token", true, true, "connect"},
	} {
		// start starts the provider that the attempt goes to, whose wait then ends.
		start := func(g *rig, then func()) {
			g.provider("acme", v1alpha1.AIDialectOpenAI, func(s *v1alpha1.AIProviderSpec) {
				if !tc.token {
					s.BaseURL = mute(g.t, then)
				}
			})
		}
		t.Run(tc.name+", an attempt of the request", func(t *testing.T) {
			g, started := newRig(t), make(chan *session, 1)
			then := func() {
				if s := <-started; tc.leaves {
					s.leave()
				} else {
					g.clk.Advance(limit)
				}
			}
			start(g, then)
			m := g.model("chat", capped(), "acme")
			r := g.route(setup{models: []*modelcall.Model{m}, spec: v1alpha1.UpstreamSpec{
				Retries: &v1alpha1.Retries{Attempts: ptr(int32(0)), PerTryTimeout: dur(limit)},
			}})
			if tc.token {
				r.up.Targets[m.Candidates[0]].Credential = tokenless(then)
			}
			s := g.send(r, request{body: chat(""), started: func(s *session) { started <- s }})
			if got, want := s.attempts(), []string{"acme failed"}; !slices.Equal(got, want) {
				t.Errorf("the attempts are %v, want %v", got, want)
			}
			if got, want := g.failures(m, 0), []string{tc.class + " 1"}; !slices.Equal(got, want) {
				t.Errorf("the failed attempts are counted as %v, want %v", got, want)
			}
		})
		for _, c := range accountCalls() {
			t.Run(tc.name+", "+c.name, func(t *testing.T) {
				g := newRig(t)
				ctx, end := context.WithCancelCause(t.Context())
				defer end(nil)
				then := func() {
					if tc.leaves {
						end(context.Canceled)
					} else {
						g.clk.Advance(limit)
					}
				}
				start(g, then)
				a := g.accounts("127.0.0.1", "acme")
				if tc.token {
					a.of["acme"].Credential = tokenless(then)
				}
				attempt, err := c.do(ctx, a, g.exchange())
				if err == nil || attempt == nil || attempt.Settlement != usage.SettlementFailed || attempt.ErrorClass != tc.class {
					t.Errorf("the attempt is %+v (%v), want one that failed for the class %s", attempt, err, tc.class)
				}
			})
		}
	}
}

// TestUnknownAccount: the name of an AIProvider that no Policy of the Revision has is a
// fault of the Node, which costs no more than that call.
func TestUnknownAccount(t *testing.T) {
	g := newRig(t)
	for _, c := range accountCalls() {
		attempt, err := c.do(t.Context(), g.accounts("127.0.0.1"), g.exchange())
		if code, _ := errcode.CodeOf(err); attempt != nil || code != "RZ-AI-014" {
			t.Errorf("%s: %+v, %v, want no attempt and RZ-AI-014", c.name, attempt, err)
		}
	}
}

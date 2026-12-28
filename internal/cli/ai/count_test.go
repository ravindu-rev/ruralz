// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// countOperation is the operation of the mock that counts for the dialect d.
func countOperation(d v1alpha1.AIDialect) mockai.Operation {
	if d == v1alpha1.AIDialectOllama {
		return mockai.Generate
	}
	return mockai.CountTokens
}

// failed is the line that says why the model of the AIProvider main was not
// measured.
func failed(model, cause string) string {
	return "ruralz ai calibrate: AIProvider main, model " + model + ": " + cause + "\n"
}

// TestCalibrateFailures reports each failure that the provider of a dialect
// documents by its status, repeats nothing the provider wrote, does not call
// again, and measures the next model of the same provider.
func TestCalibrateFailures(t *testing.T) {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
		ollama    = v1alpha1.AIDialectOllama
	)
	const (
		refused  = "the provider refuses the credentials, or their use for this model"
		noModel  = "the provider has no such model, or no count endpoint at this baseUrl"
		noCount  = "the provider has no such model, or cannot count this text for it"
		limited  = "a limit of the account is reached"
		broke    = "the provider failed or has no capacity"
		tooSlow  = "the provider took too long"
		tooLarge = "the text is too long for the provider"
	)
	for _, tc := range []struct {
		failure  mockai.Failure
		cause    string
		statuses map[v1alpha1.AIDialect]int
	}{
		{mockai.Unauthenticated, refused, map[v1alpha1.AIDialect]int{openai: 401, anthropic: 401, gemini: 401, bedrock: 403, mistral: 401, ollama: 401}},
		{mockai.Forbidden, refused, map[v1alpha1.AIDialect]int{openai: 403, anthropic: 403, gemini: 403, bedrock: 403, mistral: 403, ollama: 403}},
		{mockai.UnknownModel, noModel, map[v1alpha1.AIDialect]int{openai: 404, anthropic: 404, gemini: 404, bedrock: 404, ollama: 404}},
		{mockai.UnknownModel, noCount, map[v1alpha1.AIDialect]int{mistral: 400}},
		{mockai.UnknownEndpoint, noModel, map[v1alpha1.AIDialect]int{openai: 404, anthropic: 404, gemini: 404, bedrock: 404, mistral: 404, ollama: 404}},
		{mockai.Invalid, noCount, map[v1alpha1.AIDialect]int{openai: 400, anthropic: 400, gemini: 400, bedrock: 400, mistral: 422, ollama: 400}},
		{mockai.ContextExceeded, noCount, map[v1alpha1.AIDialect]int{openai: 400, anthropic: 400, gemini: 400, bedrock: 400, mistral: 400}},
		{mockai.TooLarge, tooLarge, map[v1alpha1.AIDialect]int{openai: 413, anthropic: 413, ollama: 413}},
		{mockai.RateLimited, limited, map[v1alpha1.AIDialect]int{openai: 429, anthropic: 429, gemini: 429, bedrock: 429, mistral: 429, ollama: 429}},
		{mockai.SpendCapped, limited, map[v1alpha1.AIDialect]int{openai: 429, anthropic: 429, mistral: 402, ollama: 402}},
		{mockai.Overloaded, broke, map[v1alpha1.AIDialect]int{openai: 503, anthropic: 529, gemini: 503, bedrock: 503, ollama: 503}},
		{mockai.Overloaded, limited, map[v1alpha1.AIDialect]int{mistral: 429}},
		{mockai.Broken, broke, map[v1alpha1.AIDialect]int{openai: 500, anthropic: 500, gemini: 500, bedrock: 500, mistral: 500, ollama: 500}},
		{mockai.ModelFailed, broke, map[v1alpha1.AIDialect]int{ollama: 502}},
		{mockai.ModelFailed, "the provider did not count", map[v1alpha1.AIDialect]int{bedrock: 424}},
		{mockai.TimedOut, tooSlow, map[v1alpha1.AIDialect]int{anthropic: 504, gemini: 504, bedrock: 408}},
	} {
		for dialect, status := range tc.statuses {
			t.Run(fmt.Sprintf("%s/%s", tc.failure, dialect), func(t *testing.T) {
				l := newLab(t)
				s := l.mock(mockai.Config{Dialect: dialect})
				if err := s.Enqueue(countOperation(dialect), mockai.Answer{Failure: tc.failure, Header: http.Header{"Retry-After": {"1"}}}); err != nil {
					t.Fatal(err)
				}
				l.provider("main", dialect, s.URL(), keyOf(dialect), "a", "b")
				l.calibrate().want(t, "calibrate", command.ExitNoResult, ratioDoc("main", "b", "1.5"),
					failed("a", fmt.Sprintf("%s (HTTP status %d)", tc.cause, status)))
				if calls := s.Calls(); len(calls) != 2 {
					t.Errorf("%d calls, want one per model", len(calls))
				}
			})
		}
	}
}

// keyOf returns the credentials that a mock of dialect d takes.
func keyOf(d v1alpha1.AIDialect) string {
	if d == v1alpha1.AIDialectOllama {
		return ""
	}
	return ownKey
}

// TestCalibrateAnswers takes a whole number above zero for a count and
// nothing else, whatever a provider or what stands at its baseUrl sends with
// status 200, and calls no other status but 200 a count.
func TestCalibrateAnswers(t *testing.T) {
	const none = "its answer has no input_tokens above zero"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		cause  string
	}{
		{"a page", 200, "<!doctype html><title>Sign in</title>", "its answer is not a JSON object"},
		{"nothing", 200, "", "its answer is not a JSON object"},
		{"a list", 200, "[6]", "its answer is not a JSON object"},
		{"half an answer", 200, `{"input_tokens": 6`, "its answer is not a JSON object"},
		{"another answer", 200, `{"total_tokens": 6}`, none},
		{"no tokens", 200, `{"input_tokens": 0}`, none},
		{"fewer than none", 200, `{"input_tokens": -6}`, none},
		{"a part of a token", 200, `{"input_tokens": 6.5}`, none},
		{"a text", 200, `{"input_tokens": "6"}`, none},
		{"null", 200, `{"input_tokens": null}`, none},
		{"more than is exact", 200, `{"input_tokens": 9007199254740992}`, none},
		{"more than a number holds", 200, `{"input_tokens": 99999999999999999999}`, none},
		{"a long answer", 200, `{"input_tokens": 6, "note": "` + strings.Repeat("a", maxAnswerBytes) + `"}`, "its answer is longer than 1 MiB"},
		{"accepted", 202, `{"input_tokens": 6}`, "the provider did not count (HTTP status 202)"},
		{"no content", 204, "", "the provider did not count (HTTP status 204)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			base := l.serve(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			l.provider("main", v1alpha1.AIDialectOpenAI, base, ownKey, "a")
			l.calibrate().want(t, "calibrate", command.ExitNoResult, "", failed("a", tc.cause))
		})
	}
}

// TestCalibrateNoCount names the member that each dialect holds the count
// in when an answer lacks it.
func TestCalibrateNoCount(t *testing.T) {
	for dialect, member := range map[v1alpha1.AIDialect]string{
		v1alpha1.AIDialectOpenAI:    "input_tokens",
		v1alpha1.AIDialectAnthropic: "input_tokens",
		v1alpha1.AIDialectGemini:    "totalTokens",
		v1alpha1.AIDialectBedrock:   "inputTokens",
		v1alpha1.AIDialectMistral:   "input_tokens",
		v1alpha1.AIDialectOllama:    "prompt_eval_count",
	} {
		t.Run(string(dialect), func(t *testing.T) {
			l := newLab(t)
			s := l.mock(mockai.Config{Dialect: dialect})
			if err := s.SetAnswer(countOperation(dialect), mockai.Answer{Raw: &mockai.Raw{Writes: [][]byte{[]byte(`{"ok":true}`)}}}); err != nil {
				t.Fatal(err)
			}
			l.provider("main", dialect, s.URL(), keyOf(dialect), "a")
			l.calibrate().want(t, "calibrate", command.ExitNoResult, "", failed("a", "its answer has no "+member+" above zero"))
		})
	}
}

// TestCalibrateRedirect follows no redirect, neither to the provider itself
// nor to another host, which the credential and the text never reach.
func TestCalibrateRedirect(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			l := newLab(t)
			other := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
			s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
			if err := s.Enqueue(mockai.CountTokens,
				mockai.Answer{Raw: &mockai.Raw{Status: status}, Header: http.Header{"Location": {other.URL() + "/v1/responses/input_tokens"}}},
				mockai.Answer{Raw: &mockai.Raw{Status: status}, Header: http.Header{"Location": {"/v1/responses/input_tokens"}}},
			); err != nil {
				t.Fatal(err)
			}
			l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), ownKey, "a", "b")
			const cause = "the provider answered with a redirect, which is never followed"
			l.calibrate().want(t, "calibrate", command.ExitNoResult, "", failed("a", cause)+failed("b", cause))
			if n, m := len(s.Calls()), len(other.Calls()); n != 2 || m != 0 {
				t.Errorf("%d calls of the provider and %d of the other host, want 2 and 0", n, m)
			}
		})
	}
}

// TestCalibrateConnection says why a provider cannot be reached or breaks
// off, and names the address only where no connection was made.
func TestCalibrateConnection(t *testing.T) {
	const broken = "the connection failed before a whole answer came"
	answering := func(a mockai.Answer) func(*lab) string {
		return func(l *lab) string {
			s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
			if err := s.SetAnswer(mockai.CountTokens, a); err != nil {
				l.t.Fatal(err)
			}
			return s.URL()
		}
	}
	certified := func(change func(*lab, *pki.LeafOptions)) func(*lab) string {
		return func(l *lab) string {
			return l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI, TLS: l.serverTLS(func(o *pki.LeafOptions) { change(l, o) })}).URL()
		}
	}
	for _, tc := range []struct {
		name string
		// base starts what stands at the baseUrl it returns.
		base  func(*lab) string
		cause string
	}{
		{"an answer cut before its status", answering(mockai.Answer{Fault: &mockai.Fault{Kind: mockai.Cut, At: mockai.BeforeHeaders()}}), broken},
		{"an answer cut halfway", answering(mockai.Answer{Fault: &mockai.Fault{Kind: mockai.Cut, At: mockai.BeforeEnd()}}), broken},
		{"an answer that ends halfway", answering(mockai.Answer{Fault: &mockai.Fault{Kind: mockai.Quit, At: mockai.BeforeEnd()}}), "its answer is not a JSON object"},
		{"another authority", func(l *lab) string { return newLab(l.t).mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI}).URL() }, "its certificate comes from no authority that this machine trusts"},
		{"another name", certified(func(_ *lab, o *pki.LeafOptions) { o.IPAddresses, o.DNSNames = nil, []string{"api.example"} }), "its certificate is for another host name"},
		{"an expired certificate", certified(func(l *lab, o *pki.LeafOptions) { o.NotAfter = l.clk.Now().Add(-time.Minute) }), "its certificate has expired or is not valid yet"},
		{"a certificate of the future", certified(func(l *lab, o *pki.LeafOptions) { o.NotBefore = l.clk.Now().Add(time.Minute) }), "its certificate has expired or is not valid yet"},
		{"a certificate of a client", certified(func(_ *lab, o *pki.LeafOptions) { o.Server, o.Client = false, true }), "its certificate cannot be verified"},
		{"cleartext HTTP", func(l *lab) string { return "https://" + listen(l.t, "HTTP/1.1 400 Bad Request\r\n\r\n") }, "there is no TLS server at its baseUrl"},
		{"another protocol", func(l *lab) string { return "https://" + listen(l.t, "220 mail.example ESMTP\r\n") }, "there is no TLS server at its baseUrl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			l.provider("main", v1alpha1.AIDialectOpenAI, tc.base(l), ownKey, "a")
			l.calibrate().want(t, "calibrate", command.ExitNoResult, "", failed("a", tc.cause))
		})
	}
}

// slow is the error of a TLS handshake that net/http gave up.
type slow struct{}

func (slow) Error() string   { return "net/http: TLS handshake timeout" }
func (slow) Timeout() bool   { return true }
func (slow) Temporary() bool { return true }

// TestUnansweredPrivate repeats neither the URL, whose query may hold a
// credential, nor the text of an error that it does not know, and reports a
// connection that a proxy or the handshake keeps waiting.
func TestUnansweredPrivate(t *testing.T) {
	dial := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 3128}, Err: errors.New("connection refused")}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"unknown", errors.New("a proxy wrote " + testKey), "the connection failed before a whole answer came"},
		{"a handshake", slow{}, "the connection took too long"},
		{"a proxy that is down", &net.OpError{Op: "proxyconnect", Net: "tcp", Err: dial}, "dial tcp 192.0.2.1:3128: connection refused"},
		{"another host", fmt.Errorf("%w: https://other.example:443", egress.ErrDestination), "the connection failed before a whole answer came"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := unanswered(&url.Error{Op: "Post", URL: "https://api.example/v1?key=" + testKey, Err: tc.err})
			if err.Error() != tc.want {
				t.Errorf("unanswered = %q, want %q", err, tc.want)
			}
		})
	}
}

// listen answers what connects to the address it returns with greeting once
// its client has sent something.
func listen(t *testing.T, greeting string) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var served sync.WaitGroup
	served.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if _, err := bufio.NewReader(c).ReadByte(); err == nil {
				_, _ = io.WriteString(c, greeting)
			}
			_ = c.Close()
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		served.Wait()
	})
	return ln.Addr().String()
}

// TestCalibrateAddress names the address of a provider that nothing listens
// at, and refuses the addresses that the egress guard of a Node does, but
// those of this machine unless RURALZ_FETCH_ALLOW says which.
func TestCalibrateAddress(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().String()
	_ = ln.Close()
	denied := func(address string) string {
		return "egress: destination address denied: " + address + " is not in RURALZ_FETCH_ALLOW\n"
	}
	for _, tc := range []struct {
		name, base, allow string
		// before and after are what the cause starts and ends with.
		before, after string
	}{
		{"nothing listens", "https://" + closed, "", "dial tcp " + closed + ": ", "\n"},
		{"the metadata address", "https://169.254.169.254", "", denied("169.254.169.254"), ""},
		{"a loopback address that is not allowed", "https://" + closed, "10.0.0.0/8", denied("127.0.0.1"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			if tc.allow != "" {
				l.environ = append(l.environ, "RURALZ_FETCH_ALLOW="+tc.allow)
			}
			l.provider("main", v1alpha1.AIDialectOpenAI, tc.base, ownKey, "a")
			r := l.calibrate()
			before := strings.TrimSuffix(failed("a", tc.before), "\n")
			if r.code != command.ExitNoResult || r.stdout != "" || !strings.HasPrefix(r.stderr, before) || !strings.HasSuffix(r.stderr, tc.after) ||
				strings.Count(r.stderr, "\n") != 1 {
				t.Errorf("calibrate = exit %d, stdout %q, stderr\n%s\nwant exit 2 and one line that starts\n%s", r.code, r.stdout, r.stderr, before)
			}
		})
	}
}

// TestCalibrateBaseURL calls the API below the path of a baseUrl and keeps
// its query, and adds no second version to that of Gemini models on
// Vertex AI.
func TestCalibrateBaseURL(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		model   string
		base    string
		want    string
	}{
		{"the root", v1alpha1.AIDialectOpenAI, "m", "/", "/v1/responses/input_tokens"},
		{"a path", v1alpha1.AIDialectAnthropic, "m", "/anthropic", "/anthropic/v1/messages/count_tokens"},
		{"a path with a slash", v1alpha1.AIDialectAnthropic, "m", "/anthropic/", "/anthropic/v1/messages/count_tokens"},
		{"an escaped path", v1alpha1.AIDialectOllama, "m", "/a%2Fb", "/a%2Fb/api/chat"},
		{"a query", v1alpha1.AIDialectMistral, "m", "/x?tenant=a%20b", "/x/v1/responses/input_tokens?tenant=a%20b"},
		{"Gemini behind a path", v1alpha1.AIDialectGemini, "m", "/google", "/google/v1beta/models/m:countTokens"},
		{
			"Gemini on Vertex AI", v1alpha1.AIDialectGemini, "m", "/v1/projects/p/locations/global/publishers/google",
			"/v1/projects/p/locations/global/publishers/google/models/m:countTokens",
		},
		{"a beta version of Vertex AI", v1alpha1.AIDialectGemini, "m", "/v1beta1/publishers/google", "/v1beta1/publishers/google/models/m:countTokens"},
		{"a name that only starts as a version", v1alpha1.AIDialectGemini, "m", "/v1-eu/v/vertex", "/v1-eu/v/vertex/v1beta/models/m:countTokens"},
		{"a model with a slash", v1alpha1.AIDialectGemini, "a/b?c", "", "/v1beta/models/a%2Fb%3Fc:countTokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			called := make(chan string, 1)
			base := l.serve(func(w http.ResponseWriter, r *http.Request) {
				called <- r.RequestURI
				_, _ = io.WriteString(w, `{"input_tokens":6,"totalTokens":6,"prompt_eval_count":6}`)
			})
			l.provider("main", tc.dialect, base+tc.base, keyOf(tc.dialect), tc.model)
			if r := l.calibrate(); r.code != command.ExitOK || r.stderr != "" {
				t.Fatalf("calibrate = exit %d, stderr %q", r.code, r.stderr)
			}
			if got := <-called; got != tc.want {
				t.Errorf("called %s, want %s", got, tc.want)
			}
		})
	}
}

// TestCalibrateHeader sends what the APIs ask for and says who calls, in the
// header fields of each dialect alone.
func TestCalibrateHeader(t *testing.T) {
	for dialect, own := range map[v1alpha1.AIDialect][]string{
		v1alpha1.AIDialectOpenAI:    {"Authorization: Bearer " + testKey},
		v1alpha1.AIDialectAnthropic: {"Anthropic-Version: 2023-06-01", "X-Api-Key: " + testKey},
		v1alpha1.AIDialectGemini:    {"X-Goog-Api-Key: " + testKey},
		v1alpha1.AIDialectBedrock:   {"Authorization: Bearer " + testKey},
		v1alpha1.AIDialectMistral:   {"Authorization: Bearer " + testKey},
		v1alpha1.AIDialectOllama:    nil,
	} {
		t.Run(string(dialect), func(t *testing.T) {
			l := newLab(t)
			s := l.mock(mockai.Config{Dialect: dialect})
			l.provider("main", dialect, s.URL(), keyOf(dialect), "a")
			if r := l.calibrate(); r.code != command.ExitOK {
				t.Fatalf("calibrate = exit %d, stderr %q", r.code, r.stderr)
			}
			var got []string
			for name, values := range s.Calls()[0].Header {
				if name != "Accept-Encoding" && name != "Content-Length" {
					got = append(got, name+": "+strings.Join(values, ", "))
				}
			}
			slices.Sort(got)
			want := append([]string{"Accept: application/json", "Content-Type: application/json", "User-Agent: ruralz/" + buildinfo.Get().Version}, own...)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("header = %q, want %q", got, want)
			}
		})
	}
}

// TestCalibrateTimeout ends a call that has no whole answer in time, a
// completion of an ollama server later than the call of a count endpoint,
// and then measures the next model.
func TestCalibrateTimeout(t *testing.T) {
	for _, tc := range []struct {
		dialect v1alpha1.AIDialect
		limit   time.Duration
		cause   string
	}{
		{v1alpha1.AIDialectOpenAI, 30 * time.Second, "no whole answer came within 30s"},
		{v1alpha1.AIDialectAnthropic, 30 * time.Second, "no whole answer came within 30s"},
		{v1alpha1.AIDialectGemini, 30 * time.Second, "no whole answer came within 30s"},
		{v1alpha1.AIDialectBedrock, 30 * time.Second, "no whole answer came within 30s"},
		{v1alpha1.AIDialectMistral, 30 * time.Second, "no whole answer came within 30s"},
		{v1alpha1.AIDialectOllama, 5 * time.Minute, "no whole answer came within 5m"},
	} {
		for name, at := range map[string]mockai.Position{"no status": mockai.BeforeHeaders(), "half a body": mockai.BeforeEnd()} {
			t.Run(string(tc.dialect)+"/"+name, func(t *testing.T) {
				l := newLab(t)
				s := l.mock(mockai.Config{Dialect: tc.dialect})
				gate := mockai.NewGate()
				if err := s.Enqueue(countOperation(tc.dialect), mockai.Answer{Holds: []mockai.Hold{{At: at, Gate: gate}}}); err != nil {
					t.Fatal(err)
				}
				l.provider("main", tc.dialect, s.URL(), keyOf(tc.dialect), "a", "b")
				r := l.start(t.Context())
				if err := gate.Wait(t.Context(), 1); err != nil {
					t.Fatal(err)
				}
				l.clk.Advance(tc.limit - time.Millisecond)
				select {
				case code := <-r.code:
					t.Fatalf("the command ended before the limit, with exit %d and stderr %q", code, r.stderr.String())
				default:
				}
				l.clk.Advance(time.Millisecond)
				r.wait().want(t, "calibrate", command.ExitNoResult, ratioDoc("main", "b", "1.5"), failed("a", tc.cause))
			})
		}
	}
}

// late is a transport whose answer comes once the call has ended, as that of
// a server that sees its client leave may.
type late struct {
	ending chan<- struct{}
	status int
	body   string
}

func (l late) RoundTrip(r *http.Request) (*http.Response, error) {
	close(l.ending)
	<-r.Context().Done()
	return &http.Response{StatusCode: l.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(l.body)), Request: r}, nil
}

// TestCountEndedCall takes no answer that comes once the call has ended for
// one, neither after its own limit nor after the end of the run.
func TestCountEndedCall(t *testing.T) {
	errGone := errors.New("the run ended")
	for _, tc := range []struct {
		name string
		end  func(clk *clocktest.Fake, cancel context.CancelCauseFunc)
		want string
	}{
		{"its limit", func(clk *clocktest.Fake, _ context.CancelCauseFunc) { clk.Advance(countTimeout) }, "no whole answer came within 30s"},
		{"the run", func(_ *clocktest.Fake, cancel context.CancelCauseFunc) { cancel(errGone) }, errGone.Error()},
	} {
		for _, answer := range []struct {
			status int
			body   string
		}{{200, `{"input_tokens":6}`}, {500, "{}"}} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, answer.status), func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				clk, ending := clocktest.New(epoch()), make(chan struct{})
				e := &endpoint{
					clock: clk, dialect: v1alpha1.AIDialectOpenAI, base: &url.URL{Scheme: "https", Host: "api.example"},
					client: &http.Client{Transport: late{ending, answer.status, answer.body}}, credential: nothing,
				}
				go func() {
					<-ending
					tc.end(clk, cancel)
				}()
				if n, err := e.count(ctx, "m", testPrompt); n != 0 || err == nil || err.Error() != tc.want {
					t.Errorf("count = %d, %v; want %q", n, err, tc.want)
				}
			})
		}
	}
}

// TestCalibrateInterrupted ends the calls of a run that is interrupted and
// prints neither a ratio nor a failure.
func TestCalibrateInterrupted(t *testing.T) {
	l := newLab(t)
	s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
	gate := mockai.NewGate()
	if err := s.Enqueue(mockai.CountTokens, mockai.Answer{}, mockai.Answer{Holds: []mockai.Hold{{Gate: gate}}}); err != nil {
		t.Fatal(err)
	}
	l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), ownKey, "a", "b", "c")
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	r := l.start(ctx)
	if err := gate.Wait(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	cancel(command.Interrupted{Signal: os.Interrupt})
	r.wait().want(t, "an interrupted run", command.ExitInterrupted, "", "")
	if calls := s.Calls(); len(calls) != 2 {
		t.Errorf("%d calls, want none after the interrupt", len(calls))
	}
}

// TestCalibrateAtOnce measures eight AIProviders at once, no more, and the
// models of one of them one after another.
func TestCalibrateAtOnce(t *testing.T) {
	const providers = maxAccounts + 3
	l := newLab(t)
	var (
		mu                    sync.Mutex
		arrived, active, most int
		ofOne                 = map[string]int{}
		full                  = make(chan struct{})
	)
	base := l.serve(func(w http.ResponseWriter, r *http.Request) {
		name := strings.Split(r.URL.Path, "/")[1]
		mu.Lock()
		if arrived++; arrived == maxAccounts {
			close(full)
		}
		active++
		most = max(most, active)
		if ofOne[name]++; ofOne[name] > 1 {
			t.Errorf("two models of %s are measured at once", name)
		}
		mu.Unlock()
		<-full
		mu.Lock()
		active--
		ofOne[name]--
		mu.Unlock()
		_, _ = io.WriteString(w, `{"input_tokens":6}`)
	})
	want := ""
	for i := range providers {
		name := fmt.Sprintf("p%02d", i)
		l.provider(name, v1alpha1.AIDialectOpenAI, base+"/"+name, ownKey, "a", "b")
		want += ratioDoc(name, "a", "1.5") + "      - model: b\n        ratio: \"1.5\"\n---\n"
	}
	l.calibrate().want(t, "calibrate", command.ExitOK, strings.TrimSuffix(want, "---\n"), "")
	mu.Lock()
	defer mu.Unlock()
	if arrived != 2*providers || most != maxAccounts {
		t.Errorf("%d calls, at most %d at once; want %d and %d", arrived, most, 2*providers, maxAccounts)
	}
}

// TestOperationOfAnotherDialect refuses a dialect that has no way to count
// here, which the schema of a later release may know.
func TestOperationOfAnotherDialect(t *testing.T) {
	if _, err := operationOf("other", "", "m", "x"); err == nil || err.Error() != "ruralz knows no count endpoint of dialect other" {
		t.Errorf("operationOf = %v", err)
	}
}

// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the deadline inside Host Functions: no guest call ends past it by more
// than what its Host Functions do with 1 MiB
// (docs/architecture/05-wasm-plugin-system.md "Host Function rules", Deadline).

// lookedAt is a fake clock on which a quarter of limit passes each time that a guest
// call with that limit looks at its deadline, and no time otherwise. Its timer of
// that limit comes an hour late, as on a machine without a processor to spare, so
// the call has to go by the clock itself.
type lookedAt struct {
	*clocktest.Fake
	limit   time.Duration
	calling atomic.Bool
	looks   atomic.Int64
}

// AfterFunc arms the timer of a guest call that starts, and any other timer.
func (c *lookedAt) AfterFunc(d time.Duration, f func()) clock.Timer {
	if d != c.limit {
		return c.Fake.AfterFunc(d, f)
	}
	c.looks.Store(0)
	c.calling.Store(true)
	return lateTimer{c.Fake.AfterFunc(d+time.Hour, f), c}
}

// lateTimer is the timer of a guest call, which is over once it stops.
type lateTimer struct {
	clock.Timer
	c *lookedAt
}

func (t lateTimer) Stop() bool {
	t.c.calling.Store(false)
	return t.Timer.Stop()
}

// Since is a look at the deadline while a guest call runs.
func (c *lookedAt) Since(t time.Time) time.Duration {
	if c.calling.Load() {
		c.looks.Add(1)
		c.Advance(c.limit / 4)
	}
	return c.Fake.Since(t)
}

// lookedAtHarness returns a harness on a lookedAt clock for calls of limit.
func lookedAtHarness(t *testing.T, limit time.Duration) (*harness, *lookedAt) {
	t.Helper()
	c := &lookedAt{limit: limit}
	h := newHarnessWith(t, func(o *Options) {
		c.Fake = o.Clock.(*clocktest.Fake)
		o.Clock = c
	})
	return h, c
}

// pemKey returns k as a PKCS #8 file.
func pemKey(t *testing.T, k any, err error) []byte {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// TestHostFunctionsLookAtTheDeadline: a Host Function that works through guest
// memory looks at the deadline once per 1 MiB and ends the call past it, whatever it
// does with the memory. What it did until then is undone.
func TestHostFunctionsLookAtTheDeadline(t *testing.T) {
	const (
		// big is where the memory begins that the functions work through, and
		// enough how much of it is too much for the deadline.
		big    = 1 << 20
		enough = 5 << 20
		// header is a list of header fields that holds one field.
		header = 64 << 10
	)
	value := strings.Repeat("v", header-4-len("x-big")-4)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	rsaPEM := pemKey(t, rsaKey, err)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecPEM := pemKey(t, ecKey, err)
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	edPEM := pemKey(t, crypto.PrivateKey(edKey), err)
	secrets := secretTable{
		{Provider: "file", Name: "/ec"}:  ecPEM,
		{Provider: "file", Name: "/ed"}:  edPEM,
		{Provider: "file", Name: "/mac"}: []byte("0123456789abcdef"),
		{Provider: "file", Name: "/rsa"}: rsaPEM,
	}
	key := func(alg string, ops ...any) map[string]any {
		return map[string]any{"x-ruralz-key": map[string]any{"algorithm": alg, "operations": ops}}
	}
	schema := map[string]any{"properties": map[string]any{
		"a": key("ES256", "sign", "verify"), "b": key("EdDSA", "sign", "verify"), "c": key("HS256", "hmac"),
		"d": key("PS256", "sign", "verify"), "e": key("RS256", "sign", "verify"),
	}}
	config := map[string]any{"a": ref("/ec"), "b": ref("/ed"), "c": ref("/mac"), "d": ref("/rsa"), "e": ref("/rsa")}
	const es256, eddsa, hs256, ps256, rs256 = 1, 2, 3, 4, 5

	mem := func(n int) []byte { return ht.Code(ht.Addr(big), ht.I32Const(ht.Size(n))) }
	out := func(n int) []byte { return ht.Code(ht.Addr(ht.Scratch), ht.I32Const(ht.Size(n))) }
	sign := func(handle, size int32) func(*ht.Guest, int) []byte {
		return func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("crypto_key_sign", ht.I32Const(handle), mem(n), ht.Addr(ht.Scratch), ht.I32Const(size)), size)
		}
	}
	// verify checks a signature that is none, for which the text is read all the same.
	verify := func(handle int32, size int) func(*ht.Guest, int) []byte {
		return func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("crypto_key_verify", ht.I32Const(handle), mem(n), out(size)), errInvalid)
		}
	}
	const (
		headers  = v1alpha1.PhaseOnRequestHeaders
		body     = v1alpha1.PhaseOnRequestBody
		response = v1alpha1.PhaseOnUpstreamResponseBody
		chunk    = v1alpha1.PhaseOnChunk
	)
	use := []v1alpha1.Capability{v1alpha1.CapabilityCryptoUse}
	tests := []struct {
		name, fn string
		caps     []v1alpha1.Capability
		in       v1alpha1.Phase
		// call has fn work through n bytes of guest memory and checks its result.
		call func(g *ht.Guest, n int) []byte
		// within is what fn gets through before the deadline, 3.5 MiB when 0.
		within int
	}{
		{name: "random_bytes", fn: "random_bytes", caps: []v1alpha1.Capability{v1alpha1.CapabilityRandomRead}, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("random_bytes", mem(n)), ht.Size(n))
		}},
		{name: "random_get", fn: "wasi.random_get", caps: []v1alpha1.Capability{v1alpha1.CapabilityRandomRead}, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("wasi.random_get", mem(n)), wasiSuccess)
		}},
		{name: "the vectors of fd_write", fn: "wasi.fd_write", caps: []v1alpha1.Capability{v1alpha1.CapabilityLogWrite}, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("wasi.fd_write", ht.I32Const(1), ht.Addr(big), ht.I32Const(ht.Size(n/8)), ht.Addr(ht.Scratch)), wasiSuccess)
		}},
		{name: "the name of request_header_get", fn: "request_header_get", caps: []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead}, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Code(
				ht.Addr(big), ht.I32Const('a'), ht.I32Const(ht.Size(n)), ht.MemoryFill(),
				ht.Check(g.Call("request_header_get", mem(n), out(16)), errAbsent))
		}},
		{name: "the name of response_header_get", fn: "response_header_get", caps: []v1alpha1.Capability{v1alpha1.CapabilityResponseHeadersRead}, in: response, call: func(g *ht.Guest, n int) []byte {
			return ht.Code(
				ht.Addr(big), ht.I32Const('a'), ht.I32Const(ht.Size(n)), ht.MemoryFill(),
				ht.Check(g.Call("response_header_get", mem(n), out(16)), errAbsent))
		}},
		{name: "request_header_get of 64 KiB after the other", fn: "request_header_get", caps: []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead}, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Repeat(n/header, ht.Check(g.Call("request_header_get", g.Str("x-big"), mem(header)), ht.Size(len(value))))
		}},
		{name: "request_headers_list of 64 KiB after the other", fn: "request_headers_list", caps: []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead}, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Repeat(n/header, ht.Check(g.Call("request_headers_list", mem(header)), header))
		}},
		{name: "request_header_set of 8 KiB after the other", fn: "request_header_set", caps: []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersWrite}, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Code(
				ht.Addr(big), ht.I32Const('a'), ht.I32Const(8<<10), ht.MemoryFill(),
				ht.Repeat(n/(8<<10), ht.Check(g.Call("request_header_set", g.Str("x-a"), mem(8<<10)), 0)))
		}},
		{name: "request_body_read", fn: "request_body_read", caps: []v1alpha1.Capability{v1alpha1.CapabilityRequestBodyRead}, in: body, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("request_body_read", ht.I64Const(0), mem(n)), ht.Size(n))
		}},
		{name: "response_body_read", fn: "response_body_read", caps: []v1alpha1.Capability{v1alpha1.CapabilityResponseBodyRead}, in: response, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("response_body_read", ht.I64Const(0), mem(n)), ht.Size(n))
		}},
		{name: "request_body_replace", fn: "request_body_replace", caps: []v1alpha1.Capability{v1alpha1.CapabilityRequestBodyWrite}, in: body, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("request_body_replace", mem(n)), 0)
		}},
		{name: "response_body_replace", fn: "response_body_replace", caps: []v1alpha1.Capability{v1alpha1.CapabilityResponseBodyWrite}, in: response, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("response_body_replace", mem(n)), 0)
		}},
		{name: "response_send", fn: "response_send", caps: []v1alpha1.Capability{v1alpha1.CapabilityResponseSend}, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("response_send", ht.I32Const(200), mem(n)), 0)
		}},
		{name: "chunk_read", fn: "chunk_read", caps: []v1alpha1.Capability{v1alpha1.CapabilityStreamRead}, in: chunk, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("chunk_read", mem(n), ht.Addr(ht.Scratch)), ht.Size(n))
		}},
		{name: "chunk_replace with a chunk of 1 MiB after the other", fn: "chunk_replace", caps: []v1alpha1.Capability{v1alpha1.CapabilityStreamWrite}, in: chunk, call: func(g *ht.Guest, n int) []byte {
			return ht.Repeat(n/stepBytes, ht.Check(g.Call("chunk_replace", mem(stepBytes)), 0))
		}},
		{name: "crypto_digest", fn: "crypto_digest", caps: use, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("crypto_digest", ht.I32Const(algSHA256), mem(n), out(32)), 32)
		}},
		{name: "crypto_digest of 64 KiB after the other", fn: "crypto_digest", caps: use, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Repeat(n/(64<<10), ht.Check(g.Call("crypto_digest", ht.I32Const(algSHA256), mem(64<<10), out(32)), 32))
		}},
		{name: "the text of crypto_hmac", fn: "crypto_hmac", caps: use, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("crypto_hmac", ht.I32Const(algSHA512), g.Str("k"), mem(n), out(64)), 64)
		}},
		{name: "the key of crypto_hmac", fn: "crypto_hmac", caps: use, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("crypto_hmac", ht.I32Const(algSHA384), mem(n), g.Str("text"), out(48)), 48)
		}},
		{name: "crypto_key_hmac", fn: "crypto_key_hmac", caps: use, in: headers, call: func(g *ht.Guest, n int) []byte {
			return ht.Check(g.Call("crypto_key_hmac", ht.I32Const(hs256), mem(n), out(32)), 32)
		}},
		{name: "crypto_key_sign with ES256", fn: "crypto_key_sign", caps: use, in: headers, call: sign(es256, 64)},
		{name: "crypto_key_sign with PS256", fn: "crypto_key_sign", caps: use, in: headers, call: sign(ps256, 256)},
		{name: "crypto_key_sign with RS256", fn: "crypto_key_sign", caps: use, in: headers, call: sign(rs256, 256)},
		{name: "crypto_key_sign with EdDSA", fn: "crypto_key_sign", caps: use, in: headers, call: sign(eddsa, 64), within: 2 << 20},
		{name: "crypto_key_verify with ES256", fn: "crypto_key_verify", caps: use, in: headers, call: verify(es256, 64)},
		{name: "crypto_key_verify with PS256", fn: "crypto_key_verify", caps: use, in: headers, call: verify(ps256, 256)},
		{name: "crypto_key_verify with RS256", fn: "crypto_key_verify", caps: use, in: headers, call: verify(rs256, 256)},
		{name: "crypto_key_verify with EdDSA", fn: "crypto_key_verify", caps: use, in: headers, call: verify(eddsa, 64), within: 2 << 20},
	}
	phases := map[v1alpha1.Phase]phase.Phase{
		headers: phase.OnRequestHeaders, body: phase.OnRequestBody, response: phase.OnUpstreamResponseBody, chunk: phase.OnChunk,
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			within := tt.within
			if within == 0 {
				within = 7 << 19
			}
			for _, c := range []struct {
				n    int
				code string
			}{{within, ""}, {enough, CodeDeadline}} {
				h, looked := lookedAtHarness(t, DefaultTimeout)
				ph := phases[tt.in]
				g := ht.NewGuest(tt.fn)
				g.Phase(phaseExport(ph), nil,
					ht.I32Const((big+enough)/pageBytes), ht.MemoryGrow(), ht.Op(ht.OpDrop),
					tt.call(g, c.n), ht.I32Const(0))
				f := h.one(pluginOpts{
					bin: g.Encode(), phases: []v1alpha1.Phase{tt.in}, caps: tt.caps, schema: schema, config: config,
				}, buildOpts{secrets: secrets})
				x := exchange(http.Header{"X-Big": {value}})
				msg := &filtertest.Message{Hdr: x.Hdr, Raw: make([]byte, c.n), Budget: &x.Budget}
				x.Msg, x.ChunkV = msg, &filtertest.Chunk{Bytes: make([]byte, c.n)}
				r := handle(f, ph, x)
				if r.Code != c.code || c.code == "" && r.Outcome != filter.Continue {
					t.Fatalf("with %d bytes Handle = %+v after %d looks at the deadline, want the code %q", c.n, r, looked.looks.Load(), c.code)
				}
				if c.code == "" {
					continue
				}
				if got := looked.looks.Load(); got != 4 {
					t.Errorf("the call looked at its deadline %d times, want 4, the last one past it", got)
				}
				if x.Budget.Reserved != 0 {
					t.Errorf("%d bytes stay reserved for a copy that the deadline ended", x.Budget.Reserved)
				}
				if got := h.rec("pol").failureCount(CodeDeadline); got != 1 {
					t.Errorf("%d failures with %s, want 1", got, CodeDeadline)
				}
			}
		})
	}
}

// TestConfigureLooksAtTheDeadline: a Host Function that rz_configure calls ends the
// start of the instance at the instantiate limit.
func TestConfigureLooksAtTheDeadline(t *testing.T) {
	h, _ := lookedAtHarness(t, instantiateTimeout)
	g := ht.NewGuest("crypto_digest")
	g.Configure(
		ht.I32Const(5<<20/pageBytes), ht.MemoryGrow(), ht.Op(ht.OpDrop),
		g.Call("crypto_digest", ht.I32Const(algSHA256), ht.I32Const(0), ht.I32Const(5<<20), ht.Addr(ht.Scratch), ht.I32Const(32)),
		ht.Op(ht.OpDrop), ht.I32Const(0))
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	p := headersPlugin(g.Encode(), v1alpha1.CapabilityCryptoUse)
	p.name, p.policy = "p", "pol"
	_, err := h.build(h.bundleOf(p), "pol", buildOpts{})
	wantCode(t, err, CodeConfigRejected)
	if !strings.Contains(err.Error(), errInstantiateDeadline.Error()) {
		t.Errorf("Build = %v, want %v", err, errInstantiateDeadline)
	}
}

// lateSource is a random source of which each read takes as long as a call may.
type lateSource struct{ clk *clocktest.Fake }

func (s *lateSource) Read(p []byte) (int, error) {
	s.clk.Advance(DefaultTimeout)
	return len(p), nil
}

// TestNoHostFunctionPastTheDeadline: a guest without a loop, which the runtime does
// not interrupt, gets no further Host Function once its deadline is past.
func TestNoHostFunctionPastTheDeadline(t *testing.T) {
	src := &lateSource{}
	h := newHarnessWith(t, func(o *Options) { o.Rand = src })
	src.clk = h.clk
	f := h.one(headersPlugin(simple([]string{"random_bytes", "log"}, nil, func(g *ht.Guest) [][]byte {
		return [][]byte{
			g.Call("log", ht.I32Const(levelInfo), g.Str("in time")), ht.Op(ht.OpDrop),
			g.Call("random_bytes", ht.Addr(ht.Scratch), ht.I32Const(8)), ht.Op(ht.OpDrop),
			g.Call("log", ht.I32Const(levelInfo), g.Str("too late")), ht.Op(ht.OpDrop),
			ht.I32Const(0),
		}
	}), v1alpha1.CapabilityRandomRead, v1alpha1.CapabilityLogWrite), buildOpts{})
	if r := handle(f, phase.OnRequestHeaders, exchange(nil)); r.Code != CodeDeadline {
		t.Errorf("Handle = %+v, want %s", r, CodeDeadline)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "in time") || strings.Contains(logs, "too late") {
		t.Errorf("the guest logged %q, want only the line in time", logs)
	}
}

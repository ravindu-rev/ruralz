// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package protocol is the protocol conformance suite
// (docs/engineering/03-testing-and-quality-strategy.md "Conformance
// suites"): the HTTP contract of Ruralz Gateway, checked over real
// sockets against a built ruralzd through its listeners. It is versioned
// with the release: the suite at a tag states that release's contract, and
// each case names the document rule it checks.
//
// # The Node under test
//
// TestMain builds ruralzd once through internal/testkit/binaries, as the
// controllable-clock build (the build tag ruralz_testclock) and a preview
// build, which serves the whole milestone in progress (the build tag
// ruralz_preview), or takes the build RURALZ_TEST_BIN_DIR names. Every test
// runs its Nodes on the process harness, internal/testkit/topology: a
// private test render, admin TLS, and one clock the test advances. Against a
// release build in RURALZ_TEST_BIN_DIR the topology runs in real time, and
// the cases that need the controllable clock, or an item that release does
// not serve, such as HTTP/3, skip with a reason (needsTestClock,
// binaries.Set.NeedServed).
//
// # Cases
//
// Wire rules: one case per rule of docs/architecture/03-data-plane.md
// "Listeners and protocols" and "Error response format",
// docs/architecture/08-security-and-identity.md "Request hardening" and
// docs/architecture/07-multi-protocol.md "HTTP intermediary behavior", on
// every client protocol: HTTP/1.1, HTTP/1.1 over TLS, h2c, HTTP/2 over TLS
// and HTTP/3. A case whose behavior crosses the hop (framing, trailers,
// hop-by-hop fields, 1xx, resets and aborts) runs on every pairing with an
// http Upstream over HTTP/1.1, HTTP/1.1 over TLS, h2c, HTTP/2 over TLS and
// HTTP/3.
//
// Compositions: docs/architecture/03-data-plane.md "Merge rules", what the
// answer of a sequential composition says of its caching, in its header and
// trailer sections, on every client protocol, and what the Response Cache
// keeps of such answers.
//
// Rego: what a client gets of a Route whose authz.opa Policy decides
// (docs/architecture/08-security-and-identity.md "OPA and Cedar schemas"), also with
// values that would take the engine too long, which count only where the Rego reads them,
// and with ones for which a built-in of the Rego has too much to do.
//
// Event streams: docs/architecture/07-multi-protocol.md "Server-Sent Events"
// and the HTTP and SSE column of "Termination per protocol", one step at a
// time: the origin sends a piece only once the client got what came of the
// last one. Streams run on every pairing as above, the ends the Node gives
// them on every client protocol.
//
// Guardrails: docs/architecture/06-ai-llm-gateway.md "Guardrail hooks" and
// "Uninspected input", with internal/testkit/mockai as an account of every
// dialect and as the two that moderate. A case about what a client reads runs in
// every API that one may use, native or façade, on a whole answer, on a stream
// and on a stream that the Node holds.
//
// gRPC calls: docs/architecture/07-multi-protocol.md "gRPC" and the gRPC column of
// "Termination per protocol", in gRPC, both forms of gRPC-Web and Connect, which the
// suite writes and reads itself, on every client protocol that carries them, and with
// the clients of grpc-go and connect-go. The Upstreams are servers of
// internal/testkit/mockgrpc behind Routes with descriptors and without, and one of them
// is the mirror of a Route. The time of a call, the share of the in-flight units, a
// Drain, Hot Reloads and health checks have a Node each.
//
// Transcoding: docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and
// reflection" in both directions, on every client protocol, with the servers of the
// gRPC calls and the origin as Upstreams: a request as the call that reaches the server,
// a call as the request that reaches the origin, the answers and statuses of both, what
// no rule takes, what does not fit and what is over a limit, files, Policies, the
// Response Cache, retries, mirrors and the end of one side; and a call that becomes a
// request that becomes a call, which ends as one that the server gets at once. The time
// of a call and Hot Reloads to other descriptors have a Node each.
//
// Agent traffic: docs/architecture/06-ai-llm-gateway.md "MCP and A2A stance"
// and "MCP Server", on the example Bundles those sections show and on some of the
// suite's own, whose tools ask HTTP services, make gRPC calls or run GraphQL
// operations, with internal/testkit/mcpclient as the MCP client and with servers and
// agents of the suite behind the Node.
//
// Model routing: docs/architecture/06-ai-llm-gateway.md "Model routing" and
// "Provider Fallback", with internal/testkit/mockai as accounts of two dialects:
// the rows of the fallback trigger matrix, those of a stream that the Node holds and
// of its own decisions included, the order in which a request tries the candidates,
// the Regions of a model, and cooldowns and breakers on the Node clock, also across a
// Hot Reload and on two Routes that share an AIModel.
//
// Token Budgets: what docs/architecture/06-ai-llm-gateway.md "Token Budget" and
// "Error answers" say of a refusal, in the words of every API of both surfaces, and
// each member of ai in the when of a Policy. What a budget counts is a matter of
// test/integration/statestore.
//
// AI dialects: the native surface and the façade of
// docs/architecture/06-ai-llm-gateway.md, with internal/testkit/mockai as an
// account of every dialect: what the provider gets of a request and the client of
// the answer, streamed and not, the errors of each API, the markers of the Prompt
// Cache in every place that an API has for one, Consumers who share an account,
// and the Region of a Node. What a client has to read of a native answer comes
// from a second mock, which the Node does not know. InvokeModel of Bedrock also has
// a Node of its own, for what no other API has: settings in the header and a body
// for one family of models, with Provider Fallback between two accounts.
//
// Several models in one Route: docs/architecture/06-ai-llm-gateway.md of that name
// and the prompt templates of docs/architecture/03-data-plane.md "Transform
// Policies", on the example Bundle that compares two models and on compositions of
// the suite's own, one with a step in the native API of every dialect.
//
// WebSocket sessions: docs/architecture/07-multi-protocol.md "WebSocket" in
// direct mode, over HTTP/1.1 and HTTP/1.1 over TLS, to an Upstream in cleartext
// and to one over TLS: the opening handshake, the messages, and one case for
// every row of "Session end", which TestWebSocketEndsCovered holds to the
// document. The test plays both peers, frame by frame (internal/testkit/wspeer).
//
// Multiplexed sessions: docs/architecture/07-multi-protocol.md "Multiplexing", on
// the same hops: the connection that the sessions of many clients share, the pages
// that may open one, the envelopes on it, and one case for every row of "End of a
// multiplexed session" and of "End of a shared connection", which
// TestMultiplexerEndsCovered holds to the document. The test plays the Upstream
// envelope by envelope (wspeer.Mux).
//
// Autobahn: every case of the Autobahn test suite against each hop of a
// session, with and without compression. The suite is a container, so its cases
// run with the container flavor of RURALZ_TEST_STATESTORE; those that may come
// to anything but a pass are named with the reason
// (docs/engineering/03-testing-and-quality-strategy.md "Autobahn cases").
//
// GraphQL operations: docs/architecture/07-multi-protocol.md "GraphQL" for Routes to
// one graphql Upstream: the request that a service gets of what a client sent, on
// every client protocol and to every transport, the requests that are refused, the
// choice among Routes by the operation, fixed operations, the mirror of a Route, trusted
// documents, and the documents that clients leave on the Node, at once and more than it
// keeps. The service of the origin reads a request with the standard library alone, so
// its result says what somebody else understands.
//
// GraphQL federation: the same section for Routes with a supergraph, of either version
// of federation, whose subgraphs are the services of internal/testkit/mockgraph: what
// each of them gets, on every client protocol and to every transport, the result that
// comes of their answers, and what is left of it when one fails in any way; clients at
// once, one that leaves, and Hot Reloads to another supergraph meanwhile; and what the
// spans, metrics and access records tell of the requests to subgraphs.
//
// GraphQL subscriptions: docs/architecture/07-multi-protocol.md "Subscriptions" and
// "Messages of a session", on Routes of both kinds. A client has a session in either of
// its protocols, whose messages the test writes one by one (internal/testkit/wspeer), or
// an event stream; a service has a connection or an event stream for each subscription,
// and the test plays that too. The operations of a session side by side and the ones that
// are refused, the bounds of a session, the pages that may open one, the Policies on each
// result, what the mirror of a Route gets of a session, and one case for every row of "End
// of an operation" and "End of a session of operations", which TestSubscriptionEndsCovered
// holds to the document.
//
// Phase mapping: the HTTP, SSE, WebSocket and gRPC columns and those of GraphQL, the query
// for an attempt and for a request to a subgraph and the subscription on a session and in
// an event stream, of docs/architecture/07-multi-protocol.md "Filter Chain applicability
// per protocol", on Routes that transcode as well, read from the ruralz.filter spans an
// OTLP sink receives and the access record onLog writes.
//
// Crowds: docs/architecture/02-configuration-model.md "Body buffering and limits" for
// bodies that take many times their length once something reads them, in GraphQL, gRPC and
// transcoded calls and in requests to models: many of them at once, to a Node that has
// room for few. Its live heap stays within limits.maxBufferedBytes and a stated amount for
// each request, every request gets its answer or the refusal of its protocol, and the Node
// serves on afterwards. Clients who run one large GraphQL operation on a supergraph share
// its plan, so the Node has room for all of them.
//
// HTTP/2 frames: Ruralz-written cases on the golang.org/x/net/http2
// Framer for the HTTP/2 rows of docs/architecture/03-data-plane.md
// "Bounded resources" and the settings the Node advertises, and the one
// GOAWAY of a Drain with the rest of its listener shutdown.
//
// HTTP/3 frames: the same for the HTTP/3 rows, with a client on QUIC alone,
// and the GOAWAY and the close of a Drain on that side.
//
// HTTP/3 listeners: discovery through Alt-Svc, Hot Reloads that keep
// HTTP/3, change it and turn it on and off, a binary upgrade, and the
// refusal in FIPS 140-3 mode.
//
// MQTT listeners: docs/architecture/07-multi-protocol.md "MQTT listeners", in MQTT
// 3.1.1 and 5.0, with mosquitto_pub, which others made, and with devices that the
// test plays (internal/gateway/device/devicetest): messages to an http Upstream
// from devices that sign in with a password, a token and a certificate, Hot
// Reloads, a binary upgrade and a Drain.
//
// Upstream HTTP versions: what each httpVersion gives, without a fallback
// to another one.
//
// Timeouts: ReadHeaderTimeout, IdleTimeout, the body read and write
// deadlines and the pre-routing write deadline, in real time and in
// parallel, each expiry asserted between its value and its value plus 2 s:
// the Go runtime enforces socket deadlines, and quic-go those of a QUIC
// connection, on the real clock in every build.
//
// Semantic Cache: docs/architecture/06-ai-llm-gateway.md "Semantic Cache", what a
// client reads of an answer that the cache gives, in every API, on every client
// protocol, as a document and as a stream, and what the telemetry says of it. The
// cases run on a Node that keeps the answers itself (driver: memory), and on a server
// with vector search, a container, with the container flavor of
// RURALZ_TEST_STATESTORE. Which answers it gives is a matter of
// test/integration/statestore.
//
// External suites: h2spec and h3spec, the clients that make tools installs,
// with a list of the cases left out and the reason of each.
//
// The other clients are the suite's own: raw HTTP/1.x connections, an HTTP/2
// client on the Framer and an HTTP/3 client on quic-go's streams, so a case
// can send what no HTTP library would and see every interim response,
// trailer field and frame. The Upstreams are in-process servers of net/http
// and, for HTTP/3, of quic-go (origin) that record what crossed the hop.
package protocol

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// node is the ruralzd under test, and digests the configuration pipeline
// that computes the digest of each Bundle a Node gets. TestMain sets both
// before any test runs, and they are only read afterwards.
var (
	node    binaries.Set
	digests *pipeline.Pipeline
)

// TestMain builds ruralzd once for the whole suite: the preview build of
// this commit on the controllable clock, or the build RURALZ_TEST_BIN_DIR
// names.
func TestMain(m *testing.M) {
	os.Exit(runSuite(m))
}

// runSuite builds the Node binary into a temporary directory that lives as
// long as the tests, and the pipeline, and returns their exit code.
func runSuite(m *testing.M) int {
	dir, err := os.MkdirTemp("", "rz-protocol-bin-")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "protocol: %v\n", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// quic-go warns on stderr when the kernel caps the receive buffer of a
	// socket, which costs the suite's own clients and origins nothing.
	if err := os.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true"); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "protocol: %v\n", err)
		return 1
	}
	root, err := binaries.RepoRoot(".")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "protocol: %v\n", err)
		return 1
	}
	node, err = binaries.Build(context.Background(), root, dir, binaries.BuildOptions{
		TestClock: true, Preview: true, Commands: []string{binaries.Ruralzd},
	})
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "protocol: %v\n", err)
		return 1
	}
	if digests, err = newPipeline(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "protocol: %v\n", err)
		return 1
	}
	return m.Run()
}

// needsTestClock skips a case that holds a Node timer still or moves it
// on command, against a ruralzd that runs on the real clock.
func needsTestClock(t testing.TB) {
	t.Helper()
	if !node.TestClock {
		t.Skipf("needs the controllable-clock ruralzd build; %s names a build on the real clock", binaries.EnvBinDir)
	}
}

// newTopology returns the process harness of t over the Node under test, whose
// Bundles pin the files of pins, if any.
func newTopology(t testing.TB, pins ...pinned) *topology.Topology {
	t.Helper()
	return topology.New(t, topology.Config{Binary: node.Ruralzd, TestClock: node.TestClock, Digest: revisionDigest(pins...)})
}

// pinned are files that a Bundle pins by digest, by the paths of their pins.
type pinned map[string][]byte

// pipelineEpoch is the fixed clock of the digest pipeline's yield timers,
// which never decide a digest.
func pipelineEpoch() time.Time { return time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC) }

// served returns what the Node under test serves.
func served() milestone.Serving {
	if node.Preview {
		return milestone.Preview()
	}
	return milestone.Released()
}

// newPipeline returns the configuration pipeline of a file-mode Node of the
// build under test.
func newPipeline() (*pipeline.Pipeline, error) {
	celc, err := cel.New()
	if err != nil {
		return nil, err
	}
	serving := served()
	return pipeline.New(pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(),
		GRPCMethods: checks.GRPCMethods(), CEL: celc, Serving: &serving, Now: pipelineEpoch,
	})
}

// revisionDigest returns the topology's digest function: the Revision
// digest the configuration pipeline computes for a one-file Bundle beside the
// files of pins, as a file-mode Node loads it without ${VAR} values.
func revisionDigest(pins ...pinned) func([]byte) (string, error) {
	return func(rendered []byte) (string, error) {
		files := fstest.MapFS{"ruralz.yaml": &fstest.MapFile{Data: rendered}}
		for _, pin := range pins {
			for path, data := range pin {
				files[path] = &fstest.MapFile{Data: data}
			}
		}
		res, err := digests.Run(context.Background(), pipeline.Request{
			Source:    loader.Source{FS: files, Path: "ruralz.yaml"},
			Variables: subst.Map{},
		})
		if err != nil {
			return "", err
		}
		if res.Validated == nil {
			return "", fmt.Errorf("the Bundle renders no Revision: %v", res.Diagnostics)
		}
		return res.Validated.Revision.Digest.String(), nil
	}
}

// clockTick is how far advancing moves the Node clock at a time, and the
// real time between two moves.
const clockTick = 20 * time.Millisecond

// advancing runs wait while the topology's clock walks with real time, so
// Node timers such as a retry backoff or the span batch interval fire while
// the test waits. It never walks faster: a request or an export under way
// then has the time its budgets give it in production. A topology on the
// real clock only runs wait.
func advancing(ctx context.Context, top *topology.Topology, wait func() error) error {
	if !top.TestClock() {
		return wait()
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(clockTick)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := top.Advance(ctx, clockTick); err != nil && !errors.Is(err, context.Canceled) {
					return
				}
			}
		}
	}()
	err := wait()
	close(stop)
	<-done
	return err
}

// guard returns a context that ends a hung exchange: a hang guard only,
// never what a case asserts.
func guard(t testing.TB, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

// exchangeGuard bounds one request and response of a case.
const exchangeGuard = 30 * time.Second

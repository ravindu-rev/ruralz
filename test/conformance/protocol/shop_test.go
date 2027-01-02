// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// shopPackage is the package of the services that the suite calls.
const shopPackage = "shop.v1"

// Methods of each service of the shop, one of every type.
const (
	// mGet and mPut take and give one message, mGet without side effects.
	mGet = "Get"
	mPut = "Put"
	// mUpload takes a stream and gives one message.
	mUpload = "Upload"
	// mWatch takes one message and gives a stream.
	mWatch = "Watch"
	// mChat takes a stream and gives one.
	mChat = "Chat"
)

// itemProto declares the message of those methods.
const itemProto = `
	message Item {
		string name = 1;
		int64 count = 2;
		bytes blob = 3;
		repeated string tags = 4;
		repeated Item parts = 5;
	}
`

// shopSet returns the descriptors of the services named: each has every method of
// the shop, and stands for a Route of its own.
func shopSet(t testing.TB, services ...string) []byte {
	t.Helper()
	var b strings.Builder
	b.WriteString(`
		syntax = "proto3";
		package ` + shopPackage + `;
	` + itemProto)
	for _, name := range services {
		b.WriteString(`
			service ` + name + ` {
				rpc ` + mGet + `(Item) returns (Item) { option idempotency_level = NO_SIDE_EFFECTS; }
				rpc ` + mPut + `(Item) returns (Item);
				rpc ` + mUpload + `(stream Item) returns (Item);
				rpc ` + mWatch + `(Item) returns (stream Item);
				rpc ` + mChat + `(stream Item) returns (stream Item);
			}
		`)
	}
	return descriptortest.Compile(t, descriptortest.Source{Name: "shop.proto", Text: b.String()})
}

// item returns an Item with a name and a count.
func item(name string, count uint64) string {
	b := protowire.AppendTag(nil, 1, protowire.BytesType)
	b = protowire.AppendString(b, name)
	b = protowire.AppendTag(b, 2, protowire.VarintType)
	return string(protowire.AppendVarint(b, count))
}

// tagged returns the Item m with one more tag.
func tagged(m, tag string) string {
	b := protowire.AppendTag([]byte(m), 4, protowire.BytesType)
	return string(protowire.AppendString(b, tag))
}

// strange returns the Item m with a field that the descriptors do not declare.
func strange(m string) string {
	b := protowire.AppendTag([]byte(m), 99, protowire.BytesType)
	return string(protowire.AppendString(b, "undeclared"))
}

// watched is how many messages mWatch answers with.
const watched = 3

// replies returns what the shop answers a call of method with the messages sent.
// Each reply holds a message of the client, so it shows what reached the service.
func replies(method string, sent []string) []string {
	var out []string
	switch method {
	case mUpload:
		var b []byte
		for _, m := range sent {
			b = protowire.AppendTag(b, 5, protowire.BytesType)
			b = protowire.AppendString(b, m)
		}
		return []string{string(b)}
	case mWatch:
		for i := range watched {
			out = append(out, tagged(sent[0], strconv.Itoa(i)))
		}
	default:
		for _, m := range sent {
			out = append(out, tagged(m, method))
		}
	}
	return out
}

// doHeader is the metadata that says how the shop answers a call.
const doHeader = "x-conformance-do"

// Behaviors of the shop. Without one it answers with replies.
const (
	// doFail ends the call with failure once the client sent its messages, and
	// doEnd with a number behind it as doFail does, with the code of that number.
	doFail = "fail"
	doEnd  = "end-"
	// doFailLate ends it with failure behind the replies.
	doFailLate = "fail-late"
	// doBusy ends the first call of a case with UNAVAILABLE at once, before it
	// reads a message, and doBusyLate does so behind its response headers.
	doBusy     = "busy"
	doBusyLate = "busy-late"
	// doLarge answers with a message of largeMessage bytes.
	doLarge = "large"
	// doPack compresses the replies.
	doPack = "pack"
	// doFresh answers with an entity tag that the Response Cache may keep for a
	// minute, and doStep hands the call to the test, which answers it.
	doFresh = "fresh"
	doStep  = "step"
	// doHold answers once the test has ended the wait of the call (visit.end).
	doHold = "hold"
)

// failure is the status that doFail, doFailLate and doEnd end a call with: a message
// outside ASCII, with a percent sign, and one detail.
func failure(code codes.Code) error {
	return mockgrpc.Status(uint32(code), failureText, wrapperspb.String(failureDetail))
}

const (
	failureText   = "100 % leer, bitte später"
	failureDetail = "aisle 7"
)

// largeMessage is the length of a reply of doLarge, over every limit of the calls
// Bundle.
const largeMessage = 2 * callLimit

// Metadata of the shop's answers: two values of one name and a binary one in the
// header section, and the same in the trailers.
const (
	leadName  = "x-lead"
	tailName  = "x-tail"
	binaryTag = "-bin"
	binaryOne = "\x00\xff\x01"
	// serverName is the field that names the server that answered.
	serverName = "x-conformance-server"
)

// visit is one call that reached the shop.
type visit struct {
	*mockgrpc.Call
	// server names the server that got it.
	server string

	mu sync.Mutex
	// msgs are the messages of the client so far, and whole says that it ended
	// them.
	msgs  []string
	whole bool

	// over takes the end of a call of doStep.
	over chan struct{}
}

// take receives the next message of the client, false at the end of them.
func (v *visit) take() (string, bool, error) {
	m, err := v.Recv()
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case errors.Is(err, io.EOF):
		v.whole = true
		return "", false, nil
	case err != nil:
		return "", false, err
	}
	v.msgs = append(v.msgs, string(m))
	return string(m), true, nil
}

// got returns the messages of the client so far, and whether it ended them.
func (v *visit) got() ([]string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.msgs), v.whole
}

// want fails the test unless m is the next message of the client. It serves a call
// of doStep.
func (v *visit) want(t testing.TB, m string) {
	t.Helper()
	got, ok, err := v.take()
	if err != nil || !ok || got != m {
		t.Fatalf("%s: the Upstream got %s (%t, %v), want the message %s", v.Procedure, brief([]byte(got)), ok, err, brief([]byte(m)))
	}
}

// wantEnd fails the test unless the client ends its messages. It serves a call of
// doStep.
func (v *visit) wantEnd(t testing.TB) {
	t.Helper()
	if m, ok, err := v.take(); ok || err != nil {
		t.Fatalf("%s: the Upstream got %s (%v), want the end of the messages", v.Procedure, brief([]byte(m)), err)
	}
}

// wantWhole waits until the client ended its messages and fails the test unless they
// are msgs. It serves a call that the shop answers itself.
func (v *visit) wantWhole(ctx context.Context, t testing.TB, msgs []string) {
	t.Helper()
	got, whole := v.got()
	for ; !whole; got, whole = v.got() {
		select {
		case <-ctx.Done():
			t.Fatalf("%s: the server %s got %q and no end of the messages", v.Procedure, v.server, got)
		case <-time.After(topology.PollInterval):
		}
	}
	if !slices.Equal(got, msgs) {
		t.Errorf("%s: the server %s got %q, want %q", v.Procedure, v.server, got, msgs)
	}
}

// say sends m to the client. It serves a call of doStep.
func (v *visit) say(t testing.TB, m string) {
	t.Helper()
	if err := v.Send([]byte(m)); err != nil {
		t.Fatalf("%s: the Upstream cannot send: %v", v.Procedure, err)
	}
}

// end ends a call of doStep with OK, and the wait of one of doHold.
func (v *visit) end() { v.over <- struct{}{} }

// wantGone fails the test unless the call ends from the side of the Node.
func (v *visit) wantGone(ctx context.Context, t testing.TB) {
	t.Helper()
	select {
	case <-v.Context().Done():
	case <-ctx.Done():
		t.Errorf("%s: the call of the Upstream goes on", v.Procedure)
	}
}

// shop is the gRPC service behind the Node of a test: servers of
// internal/testkit/mockgrpc that share a recorder keyed by caseHeader.
type shop struct {
	t       testing.TB
	servers map[string]*mockgrpc.Server
	ids     atomic.Int64
	// closing ends what the test left open.
	closing chan struct{}

	mu      sync.Mutex
	visits  map[string][]*visit
	changed chan struct{}
}

// Servers of the shop.
const (
	// shopPlain serves in cleartext, and shopTLS over TLS.
	shopPlain = "plain"
	shopTLS   = "tls"
	// shopTwin is one more in cleartext, for an Upstream with two Endpoints.
	shopTwin = "twin"
)

// startShop starts the servers of the shop on loopback, the one over TLS with a
// certificate from the topology's CA. Their reflection service answers from set, and
// their health service has the service shopPackage serving. They end with the test.
func startShop(t testing.TB, top *topology.Topology, set []byte) *shop {
	t.Helper()
	s := &shop{t: t, servers: map[string]*mockgrpc.Server{}, closing: make(chan struct{}), visits: map[string][]*visit{}, changed: make(chan struct{})}
	for _, name := range []string{shopPlain, shopTLS, shopTwin} {
		c := mockgrpc.Config{Handler: s.serve(name), Health: true, Descriptors: set}
		if name == shopTLS {
			var err error
			if c.TLS, err = top.ServerTLS(); err != nil {
				t.Fatal(err)
			}
		}
		srv, err := mockgrpc.Start(context.WithoutCancel(t.Context()), c)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(srv.Close)
		srv.SetHealth(shopPackage, mockgrpc.HealthServing)
		s.servers[name] = srv
	}
	t.Cleanup(func() { close(s.closing) })
	return s
}

// addr returns the address of the server name.
func (s *shop) addr(name string) string { return s.servers[name].Addr() }

// newCase returns a fresh ID for caseHeader.
func (s *shop) newCase() string { return "call-" + strconv.FormatInt(s.ids.Add(1), 10) }

// calls returns the calls of case id that came so far, in the order they came.
func (s *shop) calls(id string) []*visit {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.visits[id])
}

// only returns the one call of case id, failing t when another number of them came.
func (s *shop) only(t testing.TB, id string) *visit {
	t.Helper()
	vs := s.calls(id)
	if len(vs) != 1 {
		t.Fatalf("the Upstream got %d calls of %s, want 1", len(vs), id)
	}
	return vs[0]
}

// visit waits for the call number n, from 1, of case id.
func (s *shop) visit(ctx context.Context, t testing.TB, id string, n int) *visit {
	t.Helper()
	for {
		s.mu.Lock()
		vs, changed := s.visits[id], s.changed
		s.mu.Unlock()
		if len(vs) >= n {
			return vs[n-1]
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the Upstream got %d calls of %s, want %d", len(vs), id, n)
		}
	}
}

// enter records the call c of server and returns it with its number in its case.
func (s *shop) enter(server string, c *mockgrpc.Call) (*visit, int) {
	v := &visit{Call: c, server: server, over: make(chan struct{}, 1)}
	id := strings.Join(c.Metadata[strings.ToLower(caseHeader)], ",")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.visits[id] = append(s.visits[id], v)
	close(s.changed)
	s.changed = make(chan struct{})
	return v, len(s.visits[id])
}

// serve returns the handler of the calls of server.
func (s *shop) serve(server string) mockgrpc.Handler {
	return func(c *mockgrpc.Call) error {
		v, n := s.enter(server, c)
		do := strings.Join(c.Metadata[doHeader], ",")
		switch {
		case do == doStep || do == doHold:
			select {
			case <-v.over:
			case <-s.closing:
				return nil
			}
			if do == doStep {
				return nil
			}
		case do == doBusy && n == 1:
			return mockgrpc.Status(uint32(codes.Unavailable), "busy")
		case do == doBusyLate && n == 1:
			if err := c.SendHeader(); err != nil {
				return err
			}
			return mockgrpc.Status(uint32(codes.Unavailable), "busy")
		}
		lead := map[string][]string{leadName: {"one", "two"}, leadName + binaryTag: {binaryOne}, serverName: {server}}
		if do == doFresh {
			lead["cache-control"], lead["etag"] = []string{"max-age=60"}, []string{`"v1"`}
		}
		if err := c.SetHeader(lead); err != nil {
			return err
		}
		c.SetTrailer(map[string][]string{tailName: {"three", "four"}, tailName + binaryTag: {binaryOne}})
		if do == doPack {
			if err := grpc.SetSendCompressor(c.Context(), "gzip"); err != nil {
				return err
			}
		}
		return s.answer(v, do)
	}
}

// answer answers the call v by its method and by do.
func (s *shop) answer(v *visit, do string) error {
	method := v.Procedure[strings.LastIndexByte(v.Procedure, '/')+1:]
	var sent []string
	for {
		m, ok, err := v.take()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if sent = append(sent, m); method != mChat || do == doFail {
			continue
		}
		// The reply goes out before the next message comes in.
		if err := v.Send([]byte(replies(method, []string{m})[0])); err != nil {
			return err
		}
	}
	code, ends := strings.CutPrefix(do, doEnd)
	switch {
	case do == doFail:
		return failure(codes.FailedPrecondition)
	case ends:
		n, err := strconv.ParseUint(code, 10, 32)
		if err != nil {
			return err
		}
		return failure(codes.Code(n))
	case do == doLarge:
		return v.Send([]byte(item(strings.Repeat("l", largeMessage), 1)))
	case method != mChat:
		if len(sent) == 0 && method != mUpload {
			return fmt.Errorf("a call of %s without a message", method)
		}
		for _, m := range replies(method, sent) {
			if err := v.Send([]byte(m)); err != nil {
				return err
			}
		}
	}
	if do == doFailLate {
		return failure(codes.FailedPrecondition)
	}
	return nil
}

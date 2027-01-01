// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockcontrol

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/ravindu-rev/ruralz/internal/config/delta"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/relaycert"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// bound is the real-time limit of a wait for something the Node does;
// a passing test never needs it.
const bound = 30 * time.Second

// Server serves an Authority's Control Stream on loopback TLS as port 8091
// does. Its address stays the same through an outage (Down, Up).
type Server struct {
	*Authority
	// Address is the HOST:PORT a Node dials.
	Address string

	ln      *listener
	http    *http.Server
	mux     *http.ServeMux
	streams chan *Stream
	readers sync.WaitGroup

	mu       sync.Mutex
	onEnroll func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error)
	enrolls  []*controlv1.EnrollRequest
	refusal  error
	refused  map[string]error
	leaf     *tls.Certificate
	leafOf   *CA
	// names are the URI SANs of the server certificate: none for a replica.
	names []*url.URL
	// asked holds the Nodes that asked whether Ruralz Control would keep a
	// stream, which it denies while unserving is set.
	asked     []string
	unserving bool
}

// RelayID is the server ID of a Server that presents a relay's certificate.
const RelayID = "01J9ZK3M7Q8R2T4V6X8Y0A1B2D"

// Serve starts a Server of a, stopped when the test ends.
func Serve(tb testing.TB, a *Authority) *Server {
	tb.Helper()
	ln, err := new(net.ListenConfig).Listen(tb.Context(), "tcp", "127.0.0.1:0")
	check(tb, err)
	s := &Server{Authority: a, Address: ln.Addr().String(), ln: &listener{Listener: ln, conns: map[net.Conn]struct{}{}}, mux: http.NewServeMux(), streams: make(chan *Stream, 64), refused: map[string]error{}}
	s.mux.Handle(controlstream.NewHandler(s.handler()))
	s.mux.HandleFunc("GET "+relayref.Base+"{$}", s.base)
	protos := new(http.Protocols)
	protos.SetHTTP2(true)
	pool := x509.NewCertPool()
	pool.AddCert(a.NodeCA().Certificate)
	s.http = &http.Server{
		Handler: s.mux, Protocols: protos, HTTP2: controlstream.HTTP2(), ReadHeaderTimeout: bound,
		ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelDebug),
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, NextProtos: []string{tlsconf.ProtoH2}, GetCertificate: s.certificate,
			ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: pool, Time: a.clk.Now,
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.http.ServeTLS(s.ln, "", "")
	}()
	tb.Cleanup(func() {
		_ = s.http.Close()
		<-done
		s.readers.Wait()
	})
	return s
}

// certificate returns the 8091 server certificate, issued by the server CA
// the Authority has now.
func (s *Server) certificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	ca := s.ServerCA()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leafOf == ca {
		return s.leaf, nil
	}
	key, err := ecdsa.GenerateKey(ca.Key.Curve, rand.Reader)
	if err != nil {
		return nil, err
	}
	chain, err := s.Issue(ca, &key.PublicKey, x509.ExtKeyUsageServerAuth, caLife, s.names...)
	if err != nil {
		return nil, err
	}
	s.leaf, s.leafOf = &tls.Certificate{Certificate: chain, PrivateKey: key}, ca
	return s.leaf, nil
}

// AsRelay has the server present the certificate of a regional relay that serves
// clusters, on every connection from now on, in place of a replica's.
func (s *Server) AsRelay(clusters ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.names = relaycert.Relay{ServerID: RelayID, Clusters: clusters}.URIs()
	s.leaf, s.leafOf = nil, nil
}

// Handle serves h beside the Control Stream, as the Plugin pull relay is.
// Call it before a Node dials.
func (s *Server) Handle(pattern string, h http.Handler) { s.mux.Handle(pattern, h) }

// OnEnroll answers every Enroll with f; nil answers with Authority.Enroll.
func (s *Server) OnEnroll(f func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onEnroll = f
}

// Enrollments returns the EnrollRequests received so far.
func (s *Server) Enrollments() []*controlv1.EnrollRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.enrolls)
}

// Refuse refuses every new stream with err; nil accepts them again.
func (s *Server) Refuse(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusal = err
}

// RefuseNode refuses every new stream of the Node nodeID with err, as Ruralz
// Control does once it revoked the Node; every other Node may open one.
func (s *Server) RefuseNode(nodeID string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused[nodeID] = err
}

// base answers the base path of the Plugin pull relay, where a Node asks
// whether Ruralz Control would keep a stream of it
// (docs/architecture/04-control-plane-and-gitops.md "Plugin pull relay").
func (s *Server) base(w http.ResponseWriter, req *http.Request) {
	if len(req.TLS.VerifiedChains) == 0 {
		http.Error(w, "no Node certificate", http.StatusUnauthorized)
		return
	}
	id, err := nodecert.Of(req.TLS.VerifiedChains[0][0])
	if err != nil {
		http.Error(w, "not a Node certificate", http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	s.asked = append(s.asked, id.NodeID)
	unserving := s.unserving
	s.mu.Unlock()
	if unserving {
		http.Error(w, "the replica would keep no stream", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, "{}")
}

// SetServing says whether Ruralz Control tells a Node that asks that it would
// keep a stream of it. What a Node that opens one meets is Refuse's.
func (s *Server) SetServing(serving bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unserving = !serving
}

// Asked returns the node.id of every Node that asked so far whether Ruralz
// Control would keep a stream of it.
func (s *Server) Asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

// Down starts an outage: every connection ends and new ones are closed at
// once.
func (s *Server) Down() { s.ln.down() }

// Up ends the outage.
func (s *Server) Up() { s.ln.up() }

// Accept returns the next stream a Node opened, whose Hello arrived.
func (s *Server) Accept(tb testing.TB) *Stream {
	tb.Helper()
	return receive(tb, "a Node to open a stream", s.streams)
}

// Poll returns the next stream a Node opened, nil while there is none: for
// a test that moves the Node's clock until the Node dials.
func (s *Server) Poll() *Stream {
	select {
	case st := <-s.streams:
		return st
	default:
		return nil
	}
}

// NoStream fails the test when a Node opened a stream nobody accepted.
func (s *Server) NoStream(tb testing.TB) {
	tb.Helper()
	if st := s.Poll(); st != nil {
		tb.Errorf("Node %s opened a stream", st.Peer.NodeID)
	}
}

// receive returns the next value of ch, bounded in real time.
func receive[T any](tb testing.TB, what string, ch <-chan T) T {
	tb.Helper()
	t := time.NewTimer(bound)
	defer t.Stop()
	select {
	case v := <-ch:
		return v
	case <-t.C:
		tb.Fatalf("timed out waiting for %s", what)
	}
	panic("unreachable")
}

// handler returns the controlstream.Handler of the server.
func (s *Server) handler() controlstream.Handler { return handler{s} }

// handler serves the two RPCs; it keeps their names off Server.
type handler struct{ s *Server }

// Enroll records the request and answers it.
func (h handler) Enroll(_ context.Context, _ string, req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
	h.s.mu.Lock()
	h.s.enrolls = append(h.s.enrolls, req)
	f := h.s.onEnroll
	h.s.mu.Unlock()
	if f != nil {
		return f(req)
	}
	return h.s.Enroll(req)
}

// Stream hands the stream to the test and serves it until either side
// ends it.
func (h handler) Stream(ctx context.Context, peer controlstream.Peer, ss controlstream.ServerStream) error {
	h.s.mu.Lock()
	refusal := cmp.Or(h.s.refusal, h.s.refused[peer.NodeID])
	h.s.mu.Unlock()
	if refusal != nil {
		return refusal
	}
	first, err := ss.Receive()
	if err != nil {
		return err
	}
	if first.GetHello() == nil {
		return errcode.Errorf(controlstream.CodeNodeTaken, "the first message is not a Hello")
	}
	st := &Stream{
		Peer: peer, Hello: first.GetHello(), ss: ss, end: make(chan error, 1), gone: make(chan struct{}),
		answers: make(chan *controlv1.StreamRequest, queue), beats: make(chan *controlv1.Heartbeat, queue), renewals: make(chan *controlv1.RenewRequest, queue),
	}
	h.s.readers.Go(st.read)
	defer st.finish()
	select {
	case h.s.streams <- st:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-st.end:
		return err
	case <-st.gone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// queue bounds the messages of a stream a test has not read.
const queue = 1024

// Stream is one stream a Node opened.
type Stream struct {
	// Peer is the Node its certificate names and Hello its first message.
	Peer  controlstream.Peer
	Hello *controlv1.Hello

	// sending is held while a message is sent; finished is set under it once
	// the handler returns, after which nothing may be sent.
	sending  sync.Mutex
	finished bool

	ss       controlstream.ServerStream
	end      chan error
	gone     chan struct{}
	answers  chan *controlv1.StreamRequest
	beats    chan *controlv1.Heartbeat
	renewals chan *controlv1.RenewRequest
}

// read sorts the Node's messages until it closes the stream.
func (st *Stream) read() {
	defer close(st.gone)
	for {
		m, err := st.ss.Receive()
		if err != nil {
			return
		}
		switch v := m.GetMessage().(type) {
		case *controlv1.StreamRequest_Heartbeat:
			put(st.beats, v.Heartbeat)
		case *controlv1.StreamRequest_RenewRequest:
			put(st.renewals, v.RenewRequest)
		default:
			put(st.answers, m)
		}
	}
}

// put adds v to a queue, dropping the oldest entry of a full one.
func put[T any](ch chan T, v T) {
	for {
		select {
		case ch <- v:
			return
		default:
		}
		select {
		case <-ch:
		default:
		}
	}
}

// End ends the stream with err; nil ends it without one.
func (st *Stream) End(err error) {
	select {
	case st.end <- err:
	default:
	}
}

// Gone waits until the Node closed the stream.
func (st *Stream) Gone(tb testing.TB) {
	tb.Helper()
	t := time.NewTimer(bound)
	defer t.Stop()
	select {
	case <-st.gone:
	case <-t.C:
		tb.Fatal("timed out waiting for the Node to close the stream")
	}
}

// Send sends one message.
func (st *Stream) Send(tb testing.TB, m *controlv1.StreamResponse) {
	tb.Helper()
	st.sending.Lock()
	defer st.sending.Unlock()
	if st.finished {
		tb.Fatalf("the stream ended before %v was sent", m)
	}
	check(tb, st.ss.Send(m))
}

// finish waits for the message being sent and lets no other follow.
func (st *Stream) finish() {
	st.sending.Lock()
	defer st.sending.Unlock()
	st.finished = true
}

// Answer returns the Node's next Ack or Nack.
func (st *Stream) Answer(tb testing.TB) *controlv1.StreamRequest {
	tb.Helper()
	return receive(tb, "an answer", st.answers)
}

// Ack returns the Node's next answer, which must be an Ack.
func (st *Stream) Ack(tb testing.TB) *controlv1.Ack {
	tb.Helper()
	m := st.Answer(tb)
	if m.GetAck() == nil {
		tb.Fatalf("the Node answered %v, want an Ack", m)
	}
	return m.GetAck()
}

// Nack returns the Node's next answer, which must be a Nack.
func (st *Stream) Nack(tb testing.TB) *controlv1.Nack {
	tb.Helper()
	m := st.Answer(tb)
	if m.GetNack() == nil {
		tb.Fatalf("the Node answered %v, want a Nack", m)
	}
	return m.GetNack()
}

// Quiet fails the test when an answer is waiting.
func (st *Stream) Quiet(tb testing.TB) {
	tb.Helper()
	select {
	case m := <-st.answers:
		tb.Errorf("the Node answered %v", m)
	default:
	}
}

// Heartbeat returns the Node's next Heartbeat.
func (st *Stream) Heartbeat(tb testing.TB) *controlv1.Heartbeat {
	tb.Helper()
	return receive(tb, "a Heartbeat", st.beats)
}

// Latest returns the newest Heartbeat that arrived and nobody read, nil
// while there is none: for a test that moves the Node's clock until a
// Heartbeat says what it waits for.
func (st *Stream) Latest() *controlv1.Heartbeat {
	var last *controlv1.Heartbeat
	for {
		select {
		case hb := <-st.beats:
			last = hb
		default:
			return last
		}
	}
}

// RenewRequest returns the Node's next RenewRequest.
func (st *Stream) RenewRequest(tb testing.TB) *controlv1.RenewRequest {
	tb.Helper()
	return receive(tb, "a RenewRequest", st.renewals)
}

// Reply sends a HeartbeatReply; a negative count withholds
// clusterNodeCount, and a zero interval heartbeatInterval.
func (st *Stream) Reply(tb testing.TB, promotion *signed.Envelope, count int, interval time.Duration) {
	tb.Helper()
	r := &controlv1.HeartbeatReply{Promotion: wire(promotion)}
	if count >= 0 {
		n := uint32(count) //nolint:gosec // G115: a small test count.
		r.ClusterNodeCount = &n
	}
	if interval > 0 {
		r.HeartbeatInterval = durationpb.New(interval)
	}
	st.Send(tb, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_HeartbeatReply{HeartbeatReply: r}})
}

// Trust sends a TrustUpdate and returns its nonce.
func (st *Stream) Trust(tb testing.TB, u *controlv1.TrustUpdate) []byte {
	tb.Helper()
	st.Send(tb, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_TrustUpdate{TrustUpdate: u}})
	return u.GetNonce()
}

// Reconnect sends a Reconnect.
func (st *Stream) Reconnect(tb testing.TB, after time.Duration, reason controlv1.ReconnectReason) {
	tb.Helper()
	st.Send(tb, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_Reconnect{Reconnect: &controlv1.Reconnect{RetryAfter: durationpb.New(after), Reason: reason}}})
}

// Delivery holds the signed objects of a configuration message.
type Delivery struct {
	Assignment, Record signed.Envelope
	// Promotion is the Cluster's promotion, nil without one.
	Promotion *signed.Envelope
}

// Deliver signs the next assignment of digest d; promotion is nil while the
// Cluster has none.
func (a *Authority) Deliver(tb testing.TB, d revision.Digest, rolloutID string, promotion *signed.Envelope) Delivery {
	tb.Helper()
	assignment, record := a.Assign(tb, d, rolloutID)
	return Delivery{Assignment: assignment, Record: record, Promotion: promotion}
}

// wire returns the wire form of an optional envelope.
func wire(e *signed.Envelope) *controlv1.Signed {
	if e == nil {
		return nil
	}
	return controlstream.Signed(*e)
}

// SnapshotChunks returns the messages of a Snapshot of content in chunks of
// at most size bytes, all with one nonce.
func SnapshotChunks(tb testing.TB, content []byte, d Delivery, size int) []*controlv1.Snapshot {
	tb.Helper()
	nonce := Nonce(tb)
	total := uint64(len(content))
	var out []*controlv1.Snapshot
	for off := 0; off == 0 || off < len(content); off += size {
		m := &controlv1.Snapshot{Nonce: nonce, Offset: uint64(off), TotalBytes: total, Chunk: content[off:min(off+size, len(content))]}
		if off == 0 {
			m.Assignment, m.Signature, m.Promotion = controlstream.Signed(d.Assignment), controlstream.Signed(d.Record), wire(d.Promotion)
		}
		out = append(out, m)
	}
	return out
}

// Snapshot sends content as a Snapshot and returns its nonce.
func (st *Stream) Snapshot(tb testing.TB, content []byte, d Delivery) []byte {
	tb.Helper()
	chunks := SnapshotChunks(tb, content, d, controlstream.MaxChunkBytes)
	for _, c := range chunks {
		st.Send(tb, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_Snapshot{Snapshot: c}})
	}
	return chunks[0].GetNonce()
}

// NewDelta returns the Delta from content base to content next; equal
// contents make one with empty ops.
func NewDelta(tb testing.TB, base, next []byte, d Delivery) *controlv1.Delta {
	tb.Helper()
	ops, err := delta.Diff(base, next)
	check(tb, err)
	m := &controlv1.Delta{
		Nonce: Nonce(tb), BaseDigest: revision.Sum(base).String(),
		Assignment: controlstream.Signed(d.Assignment), Signature: controlstream.Signed(d.Record), Promotion: wire(d.Promotion),
	}
	for _, op := range ops {
		w := &controlv1.DeltaOp{Kind: op.Kind, Name: op.Name, Change: &controlv1.DeltaOp_Delete{Delete: &emptypb.Empty{}}}
		if op.Replace != nil {
			w.Change = &controlv1.DeltaOp_Replace{Replace: op.Replace}
		}
		m.Ops = append(m.Ops, w)
	}
	return m
}

// Delta sends a Delta and returns its nonce.
func (st *Stream) Delta(tb testing.TB, m *controlv1.Delta) []byte {
	tb.Helper()
	st.Send(tb, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_Delta{Delta: m}})
	return m.GetNonce()
}

// listener is a listener whose connections an outage ends.
type listener struct {
	net.Listener

	mu    sync.Mutex
	out   bool
	conns map[net.Conn]struct{}
}

// Accept returns the next connection made while there is no outage.
func (l *listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		l.mu.Lock()
		if !l.out {
			t := &conn{Conn: c, l: l}
			l.conns[t] = struct{}{}
			l.mu.Unlock()
			return t, nil
		}
		l.mu.Unlock()
		_ = c.Close()
	}
}

// down ends every connection and refuses new ones.
func (l *listener) down() {
	l.mu.Lock()
	l.out = true
	conns := make([]net.Conn, 0, len(l.conns))
	for c := range l.conns {
		conns = append(conns, c)
	}
	l.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// up accepts connections again.
func (l *listener) up() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.out = false
}

// conn is a tracked connection.
type conn struct {
	net.Conn
	l *listener
}

// Close closes the connection and stops tracking it.
func (c *conn) Close() error {
	c.l.mu.Lock()
	delete(c.l.conns, c)
	c.l.mu.Unlock()
	err := c.Conn.Close()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package rest is Ruralz Control's REST API on 8090
// (docs/architecture/04-control-plane-and-gitops.md "API summary",
// docs/reference/01-cli-and-api-surface.md "REST API on 8090"): versioned
// under /api/v1/, described by api/openapi/ruralz-control-v1.yaml, every
// request authenticated by a session cookie, an API token or the
// bootstrap credential and authorized against the operation registry.
// Errors are RFC 9457 problem documents with an RZ-CP code and the
// request ID. Writes, and reads of the leader's own state, run on the
// leader: a follower forwards them, over the 8092 ruralz-forward class or
// through the database that holds the Control Store, and the leader
// authenticates the original credential again.
package rest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/revocation"
	"github.com/ravindu-rev/ruralz/internal/control/stream"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Headers and cookies of the API.
const (
	// HeaderRequestID carries every response's request ID.
	HeaderRequestID = "X-Request-Id"
	// HeaderCSRF echoes the CSRF cookie on a session's writes.
	HeaderCSRF = "X-Ruralz-CSRF"
	// HeaderTOTP carries a step-up TOTP code.
	HeaderTOTP = "X-Ruralz-TOTP"
	// headerForwardedFor is the client address a follower saw, trusted
	// only on a forwarded connection.
	headerForwardedFor = "X-Ruralz-Forwarded-For"
	// headerForwardedHost is the Host the client asked the follower for,
	// trusted as that address is.
	headerForwardedHost = "X-Ruralz-Forwarded-Host"
	// headerForwardedCode is the RZ code of the answer to a forwarded
	// request, which the follower takes out of it.
	headerForwardedCode = "X-Ruralz-Forwarded-Code"
	// CookieSession and CookieCSRF are the session's cookies.
	CookieSession = "ruralz-session"
	CookieCSRF    = "ruralz-csrf"
	// realm is the WWW-Authenticate challenge of a 401.
	challenge = `Bearer realm="ruralz-control"`
)

// Store is what the API needs of the Control Store.
type Store interface {
	ServerID() controlstore.ServerID
	View(fn func(controlstore.View)) error
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error)
	Leader() (controlstore.ServerID, string)
	LeaderInfo() int64
	LiveReports() []controlstore.LiveReport
	FinalizeStatus() (controlstore.FinalizeStatus, error)
	Finalize(ctx context.Context, audit []byte) error
	RemoveVoter(ctx context.Context, id controlstore.ServerID, audit []byte) error
	RemoveRelay(ctx context.Context, id controlstore.ServerID, audit []byte) error
	TransferLeadership(ctx context.Context, from controlstore.ServerID) error
	DialLeader(ctx context.Context) (net.Conn, error)
	// WriteQuorum returns how many of voters voters a write needs.
	WriteQuorum(voters int) int
}

// Options configure a Server.
type Options struct {
	Store  Store
	Access *access.Directory
	// Joiner mints the tokens by which replicas and relays join.
	Joiner *join.Joiner
	// Loaded reports whether the replica has loaded its Control Store. Every
	// operation answers RZ-CP-004 before; nil is always.
	Loaded func() bool
	// Meter holds ruralz_control_api_requests_total and
	// ruralz_control_auth_failures_total.
	Meter *aggregate.Registry
	// Tracer traces the requests; nil traces none.
	Tracer Tracer
	// Clock times sign-in throttling and audit entries; nil is
	// clock.Real().
	Clock  clock.Clock
	Logger *slog.Logger
	// Advertise is this replica's peer address, which join tokens the
	// leader mints name.
	Advertise string
	// Nodes enrolls and revokes Nodes; nil does neither.
	Nodes Nodes
	// OpenAPI is the API's OpenAPI document.
	OpenAPI []byte
	// Backups takes backups and Node revocation lists; nil serves none.
	Backups *backup.Service
	// Live is what Nodes report to the leader; nil reports no Node.
	Live fleet.Live
	// Trust serves the trust root, the anchor sets and the online keys.
	Trust Trust
	// Revocations keeps the revocation feeds; nil serves none.
	Revocations *revocation.Service
	// GitOps serves the sources of Revisions; nil serves none.
	GitOps *GitOps
	// Rollouts runs the Rollouts, promotions and Drift; nil serves none.
	Rollouts Rollouts
}

// Server serves the REST API.
type Server struct {
	o        Options
	mux      *http.ServeMux
	ops      map[string]Operation
	handlers map[string]handler
	requests map[string][]emit.Counter
	authFail emit.Counter
	throttle *throttle
	// direct serves what clients send to 8090, and forwarded, on the leader,
	// what other replicas send on.
	direct, forwarded http.Handler
	// held counts the bytes of the bodies with source files that requests
	// hold on the leader, and waiting those of the bodies that are there whole
	// before their requests go on: of the calls that a follower forwards, and
	// of those that need no credential on the leader.
	held, waiting *budget
	// calls and uploads count the requests that a follower has with the
	// leader, uploads those whose body goes on to it as it arrives.
	calls, uploads *budget

	fwdLn  *connListener
	fwdSrv *http.Server
	// fwd is the goroutine that serves fwdLn.
	fwd goroutine.Group
}

// handler serves one operation.
type handler func(w http.ResponseWriter, req *request) error

// request is one authorized request.
type request struct {
	r         *http.Request
	op        Operation
	principal access.Principal
	source    string
	id        string
}

// allow checks that the principal holds a role for a Cluster of an
// Environment, or for the Environment with an empty cluster, which a
// scoped operation's handler calls once it knows what the request acts on.
func (q *request) allow(role, environment, cluster string) error {
	if q.principal.AllowsIn(role, environment, cluster) {
		return nil
	}
	if cluster != "" {
		return errcode.Errorf(access.CodeDenied, "%s needs the %s role for Cluster %s", q.op.Name, role, cluster)
	}
	return errcode.Errorf(access.CodeDenied, "%s needs the %s role for Environment %s", q.op.Name, role, environment)
}

// covers reports whether a list answers a Cluster of an Environment, or
// the Environment with an empty cluster, to the principal.
func (q *request) covers(environment, cluster string) bool {
	return q.principal.AllowsIn(q.op.Role, environment, cluster)
}

// who returns the request's principal for audit entries.
func (q *request) who() access.Who {
	return access.Who{Actor: q.principal.Actor(), Role: q.op.Role, Source: q.source}
}

// New builds a Server.
func New(o Options) (*Server, error) {
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Tracer == nil {
		o.Tracer = untraced{}
	}
	s := &Server{
		o: o, mux: http.NewServeMux(), ops: map[string]Operation{}, requests: map[string][]emit.Counter{},
		throttle: newThrottle(o.Clock), held: newBudget("requests with source files", maxHeld, heldShare),
		waiting: newBudget("request bodies", maxWaiting, maxWaiting/addressShare),
		calls:   newBudget("requests to the leader", maxCalls, maxCalls/addressShare),
		uploads: newBudget("uploads to the leader", maxUploads, maxUploads/addressShare),
	}
	s.direct, s.forwarded = s.pipeline(false), s.pipeline(true)
	s.handlers = handlers(s)
	for _, op := range Operations() {
		if s.handlers[op.Name] == nil {
			return nil, fmt.Errorf("rest: operation %s has no handler", op.Name)
		}
		s.ops[op.Name] = op
		s.mux.Handle(op.Method+" "+op.Path, opHandler{s: s, name: op.Name})
	}
	var err error
	for _, name := range catalog.ControlOperations() {
		for _, class := range []string{"1xx", "2xx", "3xx", "4xx", "5xx"} {
			c, cerr := o.Meter.Counter(catalog.ControlAPIRequestsTotal, name, class)
			if cerr != nil {
				return nil, fmt.Errorf("rest: %w", cerr)
			}
			s.requests[name] = append(s.requests[name], c)
		}
	}
	if s.authFail, err = o.Meter.Counter(catalog.ControlAuthFailuresTotal); err != nil {
		return nil, fmt.Errorf("rest: %w", err)
	}
	s.fwdLn = newConnListener()
	s.fwdSrv = &http.Server{
		Handler:           faultlog.Handler(o.Logger, s.forwarded),
		ReadHeaderTimeout: readHeaderTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(o.Logger.Handler(), slog.LevelDebug),
	}
	s.fwd.Go(func() { _ = s.fwdSrv.Serve(s.fwdLn) })
	return s, nil
}

// HTTP bounds of forwarded requests.
const (
	readHeaderTimeout = 10 * time.Second
	maxHeaderBytes    = 256 << 10
)

// TakeFailures returns and resets the sign-in failures counted since the
// last call, which the leader audits once a minute as session.failed.
func (s *Server) TakeFailures() int { return s.throttle.takeMinute() }

// Run watches the goroutine that serves the forwarded requests until ctx ends: its
// panic goes on in Run. Close ends it, not ctx.
func (s *Server) Run(ctx context.Context) { s.fwd.Watch(ctx) }

// Close stops serving forwarded requests.
func (s *Server) Close() {
	_ = s.fwdSrv.Close()
	s.fwd.Wait()
}

// opHandler is a mux route's operation: the mux matches it, fills the
// request's path values and runs the pipeline's operation half.
type opHandler struct {
	s    *Server
	name string
}

// ServeHTTP runs the operation with the request state serve stored.
func (h opHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if st, ok := r.Context().Value(stateKey{}).(*state); ok {
		h.s.run(w, r, st)
	}
}

// stateKey keys the request state in the context.
type stateKey struct{}

// state is one request's pipeline state across the mux.
type state struct {
	// id is the request ID, and inject writes the request's trace context
	// to the header of the one a follower sends on.
	id     string
	inject func(http.Header)
	// name is the operation's, and source the client's address.
	name, source string
	forwarded    bool
	// body is the request's body, nil without one. One that is late ends the
	// context of the request as a client that goes away does.
	body *portlimit.Body
}

// ServeHTTP serves one request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.direct.ServeHTTP(w, r) }

// pipeline returns serve with the limits on the time of a body and of an
// answer that nobody takes.
func (s *Server) pipeline(forwarded bool) http.Handler {
	return portlimit.Limit(s.o.Clock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, forwarded) }))
}

// serve runs the pipeline, in the span of the request: match, place,
// authenticate, check CSRF, authorize, step up, handle; forwarded requests
// come from a replica.
func (s *Server) serve(w http.ResponseWriter, r *http.Request, forwarded bool) {
	st := &state{name: "_unmatched", source: r.RemoteAddr, forwarded: forwarded, body: portlimit.BodyOf(r)}
	if v := r.Header.Get(headerForwardedFor); forwarded && v != "" {
		st.source = v
	}
	h, pattern := s.mux.Handler(r)
	op, matched := h.(opHandler)
	if matched {
		st.name = op.name
	}
	ctx, trace := s.o.Tracer.StartRequest(r.Context(), s.traced(r, st))
	st.id, st.inject = trace.ID, trace.Inject
	sw := &statusWriter{ResponseWriter: w, forwarded: forwarded, left: func() bool { return ctx.Err() != nil && !st.body.Late() }}
	sw.Header().Set(HeaderRequestID, st.id)
	whole := false
	defer func() { s.ended(ctx, st.name, sw, trace.End, whole) }()
	defer goroutine.Catch(faultlog.Abort(ctx, s.o.Logger))
	if matched {
		s.mux.ServeHTTP(sw, r.WithContext(context.WithValue(ctx, stateKey{}, st)))
	} else {
		status := http.StatusNotFound
		if pattern == "" && s.pathKnown(r) {
			status = http.StatusMethodNotAllowed
		}
		s.problem(sw, st.id, status, errcode.Errorf(access.CodeInvalid, "no operation %s %s", r.Method, r.URL.Path))
	}
	whole = true
}

// run serves a matched operation.
func (s *Server) run(w http.ResponseWriter, r *http.Request, st *state) {
	if s.o.Loaded != nil && !s.o.Loaded() {
		s.problem(w, st.id, http.StatusServiceUnavailable, errcode.Errorf(controlstore.CodeNoLeader, "this replica has not loaded its Control Store yet"))
		return
	}
	op := s.ops[st.name]
	if err := op.receiveBody(w, r); err != nil {
		s.problem(w, st.id, 0, err)
		return
	}
	if op.Placing == Leader && s.o.Store.LeaderInfo() != 1 {
		if st.forwarded {
			s.problem(w, st.id, http.StatusServiceUnavailable, errcode.Errorf(controlstore.CodeNoLeader, "this replica no longer leads"))
			return
		}
		s.forward(w, r, st)
		return
	}
	req := &request{r: r, op: op, source: st.source, id: st.id}
	if op.Public && !op.upload() {
		// No credential says who sends it, so its body has the bound of those
		// that a follower reads.
		done, err := s.await(r, op, netaddr.SourceOf(st.source))
		if err != nil {
			s.problem(w, st.id, 0, err)
			return
		}
		defer done()
	}
	if !op.Public {
		p, err := s.authenticate(r)
		if err != nil {
			s.problem(w, st.id, 0, err)
			return
		}
		req.principal = p
		if err := s.authorize(r.Context(), req); err != nil {
			s.problem(w, st.id, 0, err)
			return
		}
	}
	if err := s.handlers[st.name](w, req); err != nil {
		s.problem(w, st.id, 0, err)
	}
}

// pathKnown reports whether any operation serves the request's path with
// another method.
func (s *Server) pathKnown(r *http.Request) bool {
	for _, op := range s.ops {
		probe := r.Clone(r.Context())
		probe.Method = op.Method
		if h, _ := s.mux.Handler(probe); h != nil {
			if _, ok := h.(opHandler); ok {
				return true
			}
		}
	}
	return false
}

// count records the request in ruralz_control_api_requests_total.
func (s *Server) count(name string, status int) {
	class := status/100 - 1
	if c := s.requests[name]; class >= 0 && class < len(c) {
		c[class].Add(0, 1)
	}
}

// authenticate resolves the request's credential: a bearer API token or
// bootstrap credential, else the session cookie.
func (s *Server) authenticate(r *http.Request) (access.Principal, error) {
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		if len(values) > 1 {
			return access.Principal{}, errcode.Errorf(access.CodeAuthentication, "more than one Authorization field")
		}
		token, ok := strings.CutPrefix(values[0], "Bearer ")
		if !ok || token == "" {
			return access.Principal{}, errcode.Errorf(access.CodeAuthentication, "the Authorization field is not a bearer token")
		}
		return s.o.Access.AuthenticateBearer(token)
	}
	c, err := r.Cookie(CookieSession)
	if err != nil {
		return access.Principal{}, errcode.Errorf(access.CodeAuthentication, "no credential")
	}
	p, err := s.o.Access.AuthenticateSession(c.Value)
	if err != nil {
		return access.Principal{}, err
	}
	if unsafe(r.Method) && subtle.ConstantTimeCompare([]byte(r.Header.Get(HeaderCSRF)), []byte(p.CSRF)) != 1 {
		return access.Principal{}, errcode.Errorf(access.CodeDenied, "a session's write needs the %s header matching the %s cookie", HeaderCSRF, CookieCSRF)
	}
	return p, nil
}

// unsafe reports whether a method writes.
func unsafe(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
}

// authorize checks the operation's role, a token's operation scope, the
// bootstrap credential's operations, and step-up.
func (s *Server) authorize(ctx context.Context, req *request) error {
	p, op := req.principal, req.op
	if p.Kind == access.KindBootstrap {
		if !op.Bootstrap {
			return errcode.Errorf(access.CodeDenied, "the bootstrap credential may not %s", op.Name)
		}
		return nil
	}
	switch {
	case op.Role == "":
	case op.Scoped && p.AllowsAnywhere(op.Role):
	case !op.Scoped && p.Allows(op.Role, access.Global()):
	default:
		return errcode.Errorf(access.CodeDenied, "%s needs the %s role", op.Name, op.Role)
	}
	if !p.Admits(op.Name) {
		return errcode.Errorf(access.CodeDenied, "the API token's scope does not admit %s", op.Name)
	}
	if !op.StepUp {
		return nil
	}
	// Only for an operation that allows it, a token scoped to it stands in
	// for step-up, as the replacement Job's does for voter removal.
	if op.TokenStepUp && p.Kind == access.KindToken && slices.Contains(p.Operations, op.Name) {
		return nil
	}
	code := req.r.Header.Get(HeaderTOTP)
	if code == "" {
		return &stepUpError{}
	}
	if err := s.o.Access.StepUp(ctx, p.User, code); err != nil {
		if c, _ := errcode.CodeOf(err); c == access.CodeAuthentication {
			return &stepUpError{}
		}
		return err
	}
	return nil
}

// stepUpError is a missing or wrong step-up code: 403 RZ-CP-007 with
// stepUp true.
type stepUpError struct{}

func (*stepUpError) Error() string { return "step-up TOTP required: a fresh code in " + HeaderTOTP }

// problemDoc is the API's RFC 9457 problem document.
type problemDoc struct {
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Code      string `json:"code"`
	RequestID string `json:"requestId"`
	Detail    string `json:"detail,omitempty"`
	StepUp    bool   `json:"stepUp,omitempty"`
	// Diagnostics are those of a refused Bundle or definition, as
	// ruralz bundle validate --output json prints them.
	Diagnostics json.RawMessage `json:"diagnostics,omitempty"`
	// Rollout is the ID of the revert RZ-CP-006 recorded, which waits for an
	// approval.
	Rollout string `json:"rollout,omitempty"`
}

// diagnosed is an error that carries the diagnostics of a refused Bundle
// or definition for its problem document.
type diagnosed interface{ Diagnostics() json.RawMessage }

// retryAfter is the Retry-After of an answer that asks to try again
// (RZ-CP-010) without saying when (target).
const retryAfter = 5 * time.Second

// retryAfterOf returns the Retry-After of an answer that asks to try again,
// in whole seconds.
func retryAfterOf(err error) string {
	after := retryAfter
	var re *stream.RetryError
	if errors.As(err, &re) {
		after = re.After
	}
	return strconv.FormatInt(int64((after+time.Second-1)/time.Second), 10)
}

// problem writes err as a problem document; status zero derives it.
func (s *Server) problem(w http.ResponseWriter, id string, status int, err error) {
	doc := problemDoc{RequestID: id, Detail: err.Error()}
	var failure error
	var su *stepUpError
	var ds diagnosed
	if errors.As(err, &ds) {
		doc.Diagnostics = ds.Diagnostics()
	}
	if held := (*heldError)(nil); errors.As(err, &held) {
		doc.Rollout = held.rollout
	}
	code, _ := errcode.CodeOf(err)
	switch {
	case errors.As(err, &su):
		code, doc.StepUp, status = access.CodeDenied, true, http.StatusForbidden
	case errors.Is(err, access.ErrNotFound):
		code, status = access.CodeInvalid, http.StatusNotFound
	case errors.Is(err, access.ErrExists), errors.Is(err, join.ErrFull):
		code, status = access.CodeInvalid, http.StatusConflict
	case code == "" && errors.Is(err, controlstore.ErrInvalid):
		code, status = access.CodeInvalid, http.StatusBadRequest
	case code == "" && controlstore.CodeOf(err) != "":
		code = controlstore.CodeOf(err)
	case code == "":
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			code, status = access.CodeInvalid, http.StatusRequestEntityTooLarge
		} else {
			// A failure without a code is the Control Store's: no
			// quorum or leader to complete the request.
			code, failure = controlstore.CodeNoLeader, err
			if status == 0 {
				status = http.StatusInternalServerError
			}
		}
	}
	if status == 0 {
		status = statusOf(code)
	}
	if a, ok := w.(*statusWriter); ok {
		a.refused(status, code, failure)
	}
	doc.Code, doc.Status, doc.Title = code, status, http.StatusText(status)
	h := w.Header()
	h.Set("Content-Type", "application/problem+json")
	switch {
	case status == http.StatusUnauthorized:
		h.Set("WWW-Authenticate", challenge)
	case code == controlstream.CodeShed:
		h.Set("Retry-After", retryAfterOf(err))
	}
	w.WriteHeader(status)
	_ = encoder(w).Encode(doc)
}

// statusOf maps an RZ-CP or RZ-CFG code to its HTTP status
// (docs/architecture/04-control-plane-and-gitops.md "API summary"): 409
// for a refusal by the state the request met, 422 for refused content,
// 502 for a source that failed, and 503 for what a retry may find.
func statusOf(code string) int {
	switch code {
	case access.CodeInvalid:
		return http.StatusBadRequest
	case access.CodeAuthentication, "RZ-CP-018":
		return http.StatusUnauthorized
	case access.CodeDenied:
		return http.StatusForbidden
	case "RZ-CP-005", "RZ-CP-006", "RZ-CP-008", "RZ-CP-009", "RZ-CP-012", "RZ-CP-016", "RZ-CP-017", "RZ-CP-019", controlstore.CodeFinalize,
		"RZ-CP-022", "RZ-CP-023":
		return http.StatusConflict
	case "RZ-CP-024":
		return http.StatusUnprocessableEntity
	case "RZ-CP-011":
		return http.StatusBadGateway
	case controlstore.CodeNoLeader, controlstream.CodeShed, "RZ-CP-013", "RZ-CP-014", "RZ-CP-020":
		return http.StatusServiceUnavailable
	}
	if strings.HasPrefix(code, "RZ-CFG-") {
		return http.StatusUnprocessableEntity
	}
	return http.StatusInternalServerError
}

// newRequestID returns 32 random hex digits.
func newRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// decode reads a strict JSON body: one value, no unknown member.
func decode(r *http.Request, v any) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	return decodeBytes(b, v)
}

// decodeIfAny is decode for an operation whose body may be left out.
func decodeIfAny(r *http.Request, v any) error {
	b, err := io.ReadAll(r.Body)
	if err != nil || len(b) == 0 {
		return err
	}
	return decodeBytes(b, v)
}

// decodeBytes reads the bytes of a strict JSON body.
func decodeBytes(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errcode.Errorf(access.CodeInvalid, "the request body: %v", err)
	}
	if dec.More() {
		return errcode.Errorf(access.CodeInvalid, "the request body holds more than one value")
	}
	return nil
}

// writeJSON writes a JSON body.
func writeJSON(w http.ResponseWriter, status int, v any) error {
	var b bytes.Buffer
	if err := encoder(&b).Encode(v); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, err := w.Write(b.Bytes())
	return err
}

// encoder returns an encoder of bodies, which keeps <, > and & as they are:
// the diagnostics of an answer are the JSON that ruralz prints.
func encoder(w io.Writer) *json.Encoder {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc
}

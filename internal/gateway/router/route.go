// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package router

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// route is one compiled Route.
type route struct {
	index int32
	name  string
	key   routematch.Key
	// rank is the precedence position through the any-host entry; within
	// one host entry it orders Routes by ranks 2 to 8.
	rank routematch.Rank
	// hosts are the distinct host entries; the any-host pattern alone for
	// a Route without hosts.
	hosts []routematch.HostPattern

	// At most one of exact, tmpl, prefix and regex is set; none for a
	// Route without a path.
	exact  string
	tmpl   *template
	prefix string
	regex  *regexp.Regexp

	methods []string
	headers []routematch.HeaderMatcher
	// grpc is "/<service>/<method>", or "/<service>/" matched as a prefix
	// when grpcPrefix is set; empty without a grpc criterion.
	grpc       string
	grpcPrefix bool
	// graphql is the graphql criterion, nil without one.
	graphql *operation
	when    expr.Program
}

// operation is a graphql criterion: the members of an operation that it
// compares, and what they have to be.
type operation struct {
	needs graphql.Needs
	want  graphql.Selector
}

// compileRoute checks and compiles in's criteria.
func compileRoute(in *Route) (*route, error) {
	c := routematch.CriteriaOf(in.Match)
	if c.Topic != "" {
		return nil, errcode.Errorf(routematch.CodeInvalid, "match.topic takes messages, and the listener has requests")
	}
	if err := checkWhen(&c, in); err != nil {
		return nil, err
	}
	rt := &route{index: in.Index, name: in.Name, key: routematch.MatchKey(&c), methods: c.Methods, when: in.When}
	if err := rt.compilePath(c.Path); err != nil {
		return nil, err
	}
	rank, err := routematch.RankOf(routematch.HostPattern{}, &c, in.Name)
	if err != nil {
		return nil, err
	}
	rt.rank = rank
	if rank.Path == routematch.PathTemplate {
		rt.tmpl = newTemplate(rank.Template)
	}
	seen := make(map[string]bool, len(c.Hosts))
	for _, h := range c.Hosts {
		p, err := routematch.ParseHostPattern(h)
		if err != nil {
			return nil, err
		}
		if s := p.String(); !seen[s] {
			seen[s] = true
			rt.hosts = append(rt.hosts, p)
		}
	}
	if len(rt.hosts) == 0 {
		rt.hosts = []routematch.HostPattern{{}}
	}
	if rt.headers, err = compileHeaders(c.Headers); err != nil {
		return nil, err
	}
	if g := c.GRPC; g != nil {
		switch {
		case g.Service == "":
			return nil, errcode.Errorf(routematch.CodeInvalid, "match.grpc.service is empty")
		case g.Method == "":
			rt.grpc, rt.grpcPrefix = "/"+g.Service+"/", true
		default:
			rt.grpc = "/" + g.Service + "/" + g.Method
		}
	}
	if g := c.GraphQL; g != nil {
		if rt.graphql, err = compileOperation(g); err != nil {
			return nil, err
		}
	}
	return rt, nil
}

// checkWhen checks that in has a compiled program exactly where its criteria c have a
// match.when.
func checkWhen(c *routematch.Criteria, in *Route) error {
	switch {
	case c.When != "" && in.When == nil:
		return errors.New("match.when has no compiled program")
	case c.When == "" && in.When != nil:
		return errors.New("a match.when program is set without match.when")
	default:
		return nil
	}
}

// compileHeaders compiles the headers criteria.
func compileHeaders(hs []routematch.HeaderCriteria) ([]routematch.HeaderMatcher, error) {
	var out []routematch.HeaderMatcher
	for _, h := range hs {
		m, err := routematch.CompileHeader(h)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// compileOperation compiles a graphql criterion. One that sets nothing matches
// every operation.
func compileOperation(g *routematch.GraphQLCriteria) (*operation, error) {
	op := &operation{
		needs: graphql.Needs{Type: g.OperationType != "", Name: g.OperationName != ""},
		want:  graphql.Selector{Type: syntax.OperationType(g.OperationType), Name: g.OperationName},
	}
	switch op.want.Type {
	case "", syntax.Query, syntax.Mutation, syntax.Subscription:
		return op, nil
	default:
		return nil, errcode.Errorf(routematch.CodeInvalid, "match.graphql.operationType is %q; want query, mutation or subscription", g.OperationType)
	}
}

// compilePath checks p, which sets exactly one form, and keeps the exact
// path, prefix or regex in matching form; a template is kept from its
// rank.
func (rt *route) compilePath(p *routematch.PathCriteria) error {
	if p == nil {
		return nil
	}
	forms := 0
	for _, s := range []string{p.Exact, p.Prefix, p.Template, p.Regex} {
		if s != "" {
			forms++
		}
	}
	if forms != 1 {
		return errcode.Errorf(routematch.CodeInvalid, "match.path sets %d of exact, prefix, template and regex; want exactly one", forms)
	}
	var err error
	switch {
	case p.Exact != "":
		rt.exact, err = normalized(p.Exact)
	case p.Prefix != "":
		rt.prefix, err = normalized(p.Prefix)
	case p.Regex != "":
		rt.regex, err = routematch.CompileRegex(p.Regex)
	}
	return err
}

// normalized checks an exact path or prefix and returns the normalized
// form the Router matches.
func normalized(s string) (string, error) {
	if err := routematch.CheckPath(s); err != nil {
		return "", err
	}
	return routematch.NormalizePath(s)
}

// grpcMatch reports whether path passes the grpc criterion.
func (rt *route) grpcMatch(path string) bool {
	if rt.grpcPrefix {
		return strings.HasPrefix(path, rt.grpc)
	}
	return path == rt.grpc
}

// template is a compiled path template and where its captures are.
type template struct {
	t routematch.Template
	// names and segs are the parameter names and the 0-based positions of
	// their segments, in template order.
	names []string
	segs  []int
}

// newTemplate returns the compiled form of t.
func newTemplate(t routematch.Template) *template {
	tp := &template{t: t}
	for i, s := range t.Segments {
		if s.Param != "" {
			tp.names = append(tp.names, s.Param)
			tp.segs = append(tp.segs, i)
		}
	}
	return tp
}

// Captures returns the function that a snapshot.Route has for the captures of its
// path template (snapshot.Route.Captures), for the match criteria m, or nil when
// they have no template. Its error is a template that does not parse.
func Captures(m *v1alpha1.RouteMatch) (func(path string) ([]expr.Param, bool), error) {
	c := routematch.CriteriaOf(m)
	if c.Path == nil || c.Path.Template == "" {
		return nil, nil
	}
	t, err := routematch.ParseTemplate(c.Path.Template)
	if err != nil {
		return nil, err
	}
	tp := newTemplate(t)
	return func(path string) ([]expr.Param, bool) {
		if _, ok := tp.t.Match(path, make([]string, 0, len(tp.names))); !ok {
			return nil, false
		}
		return tp.capture(path, make([]expr.Param, 0, len(tp.names))), true
	}, nil
}

// capture appends the captures of path, which tp matches, to params: each
// decoded for request.pathParams and as the path holds it, still
// percent-encoded, for request.rawPathParams (a substring of path, so it
// costs no allocation).
func (tp *template) capture(path string, params []expr.Param) []expr.Param {
	k := 0
	for i, seg := 1, 0; k < len(tp.segs) && i <= len(path); seg++ {
		s, next := routematch.NextSegment(path, i)
		if seg == tp.segs[k] {
			params = append(params, expr.Param{Name: tp.names[k], Value: routematch.DecodeParam(s), Raw: s})
			k++
		}
		i = next
	}
	return params
}

// matcher is the state of one Match call.
type matcher struct {
	q *snapshot.MatchRequest
	// preflight is the method a CORS preflight asks for, "" for any other
	// request (preflightMethod).
	preflight string
	// params is the caller's storage, length 0.
	params []expr.Param
	// route is the winner's index, -1 until a Route wins; won holds its
	// captures.
	route int32
	won   []expr.Param
	// err is the RZ-RT-006 error of a failed match.when.
	err error
	// undecided is the graphql criterion that ended the match, since the
	// request was not read for what it compares; nil for any other end.
	undecided *operation
	// calls is set once a call in JSON went past a Route with match.graphql: the next
	// Route that matches it gets it only with match.grpc.
	calls bool
}

// try checks rt's criteria beyond host and path, in the order of
// docs/architecture/03-data-plane.md Figure 2. It reports whether matching
// is over: rt won, its match.when failed, rt matches a call in JSON that it may
// not have, or the request is to be read for the operation that its match.graphql
// compares, which comes last: no request is read for a Route that its header
// section alone keeps from it.
func (m *matcher) try(rt *route) bool {
	q := m.q
	if !routematch.MethodMatch(rt.methods, q.Method) && (m.preflight == "" || !slices.Contains(rt.methods, m.preflight)) {
		return false
	}
	if len(rt.headers) > 0 && !m.headersHold(rt) {
		return false
	}
	if rt.grpc != "" && !rt.grpcMatch(q.Path) {
		return false
	}
	params := m.params
	if rt.tmpl != nil {
		params = rt.tmpl.capture(q.Path, params)
	}
	if rt.when != nil && !m.whenHolds(rt, params) {
		return m.err != nil
	}
	if rt.graphql != nil {
		ok, known := rt.graphql.match(&q.Operation)
		if !known {
			m.undecided = rt.graphql
			return true
		}
		if !ok {
			m.calls = q.Operation.Call
			return false
		}
	}
	if m.calls && rt.grpc == "" {
		// A Route in front of those for calls may be there to refuse, so none
		// behind it gets the call.
		return true
	}
	m.route, m.won = rt.index, params
	return true
}

// headersHold reports whether the request meets the headers criteria of rt.
func (m *matcher) headersHold(rt *route) bool {
	for i := range rt.headers {
		if h := &rt.headers[i]; !h.Match(fieldLines(m.q.Header, h)) {
			return false
		}
	}
	return true
}

// whenHolds reports whether the match.when of rt is true for the request, with params
// as what its path captures. One that fails sets err, which ends the matching.
func (m *matcher) whenHolds(rt *route, params []expr.Param) bool {
	m.setPathParams(params)
	ok, err := rt.when.EvalBool(m.q.Vars)
	if err != nil {
		m.err = errcode.Wrap(codeWhen, fmt.Errorf("router: route %q: match.when: %w", rt.name, err))
	}
	return ok && err == nil
}

// result returns what the matching has found, and leaves the captures of the winner in
// the activation, or none.
func (m *matcher) result() snapshot.MatchResult {
	if m.route < 0 {
		m.setPathParams(m.params)
		res := snapshot.MatchResult{Route: -1, Err: m.err}
		if m.undecided != nil {
			res.Undecided, res.Needs = true, m.undecided.needs
		}
		return res
	}
	m.setPathParams(m.won)
	return snapshot.MatchResult{Route: m.route, Params: m.won}
}

// match reports whether op, what is known of the request's operation, is what
// the criterion wants. known is false while that takes more than op says: a
// member that differs decides alone, whatever another one is.
func (c *operation) match(op *snapshot.Operation) (ok, known bool) {
	switch {
	case op.None,
		c.needs.Type && op.Known.Type && op.Type != c.want.Type,
		c.needs.Name && op.Known.Name && op.Name != c.want.Name:
		return false, true
	case !op.Read, c.needs.Type && !op.Known.Type, c.needs.Name && !op.Known.Name:
		return false, false
	default:
		return true, true
	}
}

// setPathParams sets request.pathParams of the activation, if any.
func (m *matcher) setPathParams(p []expr.Param) {
	if v := m.q.Vars; v != nil && v.Request != nil {
		v.Request.PathParams = p
	}
}

// fieldLines returns the field lines of h's header as CEL request.headers
// reads them (expr.JoinedHeader): those of the canonical key, else of the
// smallest key equal to the name under ASCII case folding.
func fieldLines(hdr http.Header, h *routematch.HeaderMatcher) []string {
	if lines, ok := hdr[h.Key]; ok {
		return lines
	}
	var (
		best  string
		lines []string
		found bool
	)
	for k, vs := range hdr {
		if equalFoldLower(k, h.Name) && (!found || k < best) {
			best, lines, found = k, vs, true
		}
	}
	return lines
}

// equalFoldLower reports whether s equals lower, an ASCII lower-case
// name, under ASCII case folding.
func equalFoldLower(s, lower string) bool {
	if len(s) != len(lower) {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

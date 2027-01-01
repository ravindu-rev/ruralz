// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package router

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// Topics is the compiled Router of an event source, or of an mqtt or mqtts listener:
// it maps a message to the Route with match.topic that takes it.
type Topics struct {
	root      topicNode
	sep       byte
	maxParams int
}

// Compile-time check of the contract.
var _ snapshot.Router = (*Topics)(nil)

// CompileTopics builds the Router of an event source or an MQTT listener from the
// Routes bound to it. sep is the separator between the levels of its topics
// (routematch.LevelSeparator).
func CompileTopics(sep byte, routes []Route) (*Topics, error) {
	r := &Topics{sep: sep}
	compiled := make([]*topicRoute, len(routes))
	for i := range routes {
		rt, err := compileTopicRoute(&routes[i], sep)
		if err != nil {
			return nil, fmt.Errorf("router: route %q: %w", routes[i].Name, err)
		}
		compiled[i] = rt
		r.maxParams = max(r.maxParams, len(rt.names))
	}
	if err := distinct(compiled, func(rt *topicRoute) *route { return &rt.route }); err != nil {
		return nil, err
	}
	// Two Routes in one list have the same levels but for the names, so the
	// precedence order restricted to a list is that of the constraints and the name.
	slices.SortStableFunc(compiled, func(a, b *topicRoute) int { return routematch.CompareTopics(&a.rank, &b.rank) })
	for _, rt := range compiled {
		r.root.add(rt)
	}
	return r, nil
}

// MaxParams returns the most names of any topic of the Router: with params of at least
// this capacity, Match stores what they stand for without allocating.
func (r *Topics) MaxParams() int { return r.maxParams }

// Match implements snapshot.Router. q.Path is the path of the message
// (routematch.TopicPath), and q.Header its header section. The result is that of
// Router.Match, and never Undecided.
func (r *Topics) Match(q *snapshot.MatchRequest, params []expr.Param) snapshot.MatchResult {
	m := topicMatcher{matcher: matcher{q: q, params: params[:0], route: -1}, sep: r.sep}
	if strings.HasPrefix(q.Path, "/") {
		r.root.match(&m, 0, 1, m.params)
	}
	return m.result()
}

// topicRoute is one compiled Route with match.topic. Of route it has the index, the
// name, the key and the headers and when criteria.
type topicRoute struct {
	route
	rank routematch.TopicRank
	// names are the names in the topic, left to right.
	names []string
}

// compileTopicRoute checks and compiles in's criteria.
func compileTopicRoute(in *Route, sep byte) (*topicRoute, error) {
	c := routematch.CriteriaOf(in.Match)
	if others := routematch.BesideTopic(&c); len(others) > 0 {
		return nil, errcode.Errorf(routematch.CodeInvalid, "match.%s beside match.topic, where only headers and when can stand", others[0])
	}
	if err := checkWhen(&c, in); err != nil {
		return nil, err
	}
	rank, err := routematch.TopicRankOf(&c, sep, in.Name)
	if err != nil {
		return nil, err
	}
	headers, err := compileHeaders(c.Headers)
	if err != nil {
		return nil, err
	}
	rt := &topicRoute{
		route: route{index: in.Index, name: in.Name, key: routematch.MatchKey(&c), headers: headers, when: in.When},
		rank:  rank,
	}
	for i := range rank.Topic.Levels {
		if n := rank.Topic.Levels[i].Param; n != "" {
			rt.names = append(rt.names, n)
		}
	}
	return rt, nil
}

// topicNode is one node of the trie over the levels of the topics.
type topicNode struct {
	// literal holds the next nodes by the text of a level as a path has it, whose
	// longest has longest bytes, and param the one behind a {name}.
	literal map[string]*topicNode
	longest int
	param   *topicNode
	// ends holds the Routes whose topic ends at the node, and rest those whose
	// {name...} takes what comes behind it, each in precedence order.
	ends, rest []*topicRoute
}

// add inserts rt. CompileTopics adds the Routes in precedence order, so every list
// stays sorted.
func (n *topicNode) add(rt *topicRoute) {
	for i := range rt.rank.Topic.Levels {
		switch l := &rt.rank.Topic.Levels[i]; {
		case l.Rest:
			n.rest = append(n.rest, rt)
			return
		case l.Param != "":
			if n.param == nil {
				n.param = new(topicNode)
			}
			n = n.param
		default:
			if n.literal == nil {
				n.literal = make(map[string]*topicNode)
			}
			next := n.literal[l.Literal]
			if next == nil {
				next = new(topicNode)
				n.literal[l.Literal] = next
				n.longest = max(n.longest, len(l.Literal))
			}
			n = next
		}
	}
	n.ends = append(n.ends, rt)
}

// match tries the Routes below n for the levels of the path from byte i on, the first
// of which has number depth: depth first, a literal before a {name} and that before a
// {name...}, which is the order of docs/architecture/03-data-plane.md "Precedence".
// params are what the names on the way to n stand for. It reports whether matching is
// over.
//
// It comes to every node at most once and looks at no more of the path than the nodes
// have levels, so neither many levels nor a long one cost more than the Routes that
// there are.
func (n *topicNode) match(m *topicMatcher, depth, i int, params []expr.Param) bool {
	path := m.q.Path
	if i > len(path) {
		return m.try(n.ends, params)
	}
	if len(n.literal) > 0 || n.param != nil {
		end := m.end(depth, i)
		level := path[i:end]
		if len(level) <= n.longest {
			if next := n.literal[level]; next != nil && next.match(m, depth+1, end+1, params) {
				return true
			}
		}
		if n.param != nil && level != "" && n.param.match(m, depth+1, end+1, append(params, expr.Param{Raw: level})) {
			return true
		}
	}
	return len(n.rest) > 0 && m.try(n.rest, append(params, expr.Param{Raw: path[i:]}))
}

// knownLevels is how many levels of a path a topicMatcher remembers the ends of.
const knownLevels = 16

// topicMatcher is the state of one Match call of a Topics.
type topicMatcher struct {
	matcher
	sep byte
	// ends holds where the first known levels of the path end: all nodes of one
	// depth ask for the same level.
	ends  [knownLevels]int32
	known int
}

// end returns where the level of the path ends that has number depth and begins at
// byte i.
func (m *topicMatcher) end(depth, i int) int {
	if depth < m.known {
		return int(m.ends[depth])
	}
	end := len(m.q.Path)
	if j := strings.IndexByte(m.q.Path[i:], m.sep); j >= 0 {
		end = i + j
	}
	if depth < len(m.ends) {
		// The walk is depth first, so the ends of the levels before are known.
		m.ends[depth] = int32(end) //nolint:gosec // G115: a path is far shorter than 2 GiB.
		m.known = depth + 1
	}
	return end
}

// try checks the headers and the when of routes, which end at one node, in their order.
// params are what the names in their topics stand for: the values are the same for all
// of them, and the names their own. It reports whether matching is over.
func (m *topicMatcher) try(routes []*topicRoute, params []expr.Param) bool {
	for _, rt := range routes {
		if len(rt.headers) > 0 && !m.headersHold(&rt.route) {
			continue
		}
		for i := range params {
			p := &params[i]
			if p.Name = rt.names[i]; p.Value == "" {
				p.Value = routematch.DecodeParam(p.Raw)
			}
		}
		if rt.when != nil && !m.whenHolds(&rt.route, params) {
			if m.err != nil {
				return true
			}
			continue
		}
		m.route, m.won = rt.index, params
		return true
	}
	return false
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reach

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// pattern is a criterion that looks at a path segment by segment, where a path
// has the segments between its slashes, empty ones too, and "/" has one that is
// empty: every segment of the path fits that of the pattern, and an open pattern
// has any number of further ones after them.
type pattern struct {
	segments []segment
	open     bool
}

// segment is what one segment of a path has to be.
type segment struct {
	// text is the segment itself when kind is fixed.
	text string
	kind segmentKind
}

// segmentKind says which segments fit a [segment].
type segmentKind uint8

const (
	// fixed is one text.
	fixed segmentKind = iota
	// filled is any text but the empty one.
	filled
	// free is any text.
	free
)

// ofPath returns the pattern of an exact path or of a prefix, in the normalized
// form that the Router compares. A prefix matches on segment boundaries as
// [routematch.PrefixMatch] does: one that ends with a slash leaves the segment
// after it free.
func ofPath(s string, prefix bool) (pattern, error) {
	if err := routematch.CheckPath(s); err != nil {
		return pattern{}, err
	}
	path, err := routematch.NormalizePath(s)
	if err != nil {
		return pattern{}, err
	}
	p := pattern{open: prefix}
	for i := 1; i <= len(path); {
		var text string
		text, i = routematch.NextSegment(path, i)
		p.segments = append(p.segments, segment{text: text})
	}
	if last := len(p.segments) - 1; prefix && p.segments[last].text == "" {
		p.segments[last].kind = free
	}
	return p, nil
}

// ofTemplate returns the pattern of a path template.
func ofTemplate(s string) (pattern, error) {
	t, err := routematch.ParseTemplate(s)
	if err != nil {
		return pattern{}, err
	}
	var p pattern
	for _, s := range t.Segments {
		if s.Param != "" {
			p.segments = append(p.segments, segment{kind: filled})
		} else {
			p.segments = append(p.segments, segment{text: s.Literal})
		}
	}
	if t.TrailingSlash || len(t.Segments) == 0 {
		p.segments = append(p.segments, segment{})
	}
	return p, nil
}

// level says how many of the paths of t fit p.
//
// It looks at the paths by their number of segments, from one segment up. A
// path of so many segments fits when each segment does, whatever the others
// are, so one look at each segment tells for every length: with the verb behind
// it, as the last segment, and without, as one before others.
func (p *pattern) level(t *paths) Level {
	own, open, suffix := t.segments, false, t.suffix()
	switch n := len(own); {
	case n == 0:
		own = []httprule.Segment{{}}
	case own[n-1].Kind == httprule.Rest:
		own, open = own[:n-1], true
	}
	some, all := false, true
	for i := 0; ; i++ {
		// Behind the segments of t and p, those of an open one are free.
		s, q := httprule.Segment{Kind: httprule.Rest}, segment{kind: free}
		if i < len(own) {
			s = own[i]
		}
		if i < len(p.segments) {
			q = p.segments[i]
		}
		last, fits := i+1 >= len(own), i+1 >= len(p.segments)
		if last {
			level := None
			if fits {
				level = compare(s, suffix, q)
			}
			some, all = some || level != None, all && level == All
			if !open {
				break
			}
		}
		// The paths that go on.
		level := None
		if !fits || p.open {
			level = compare(s, "", q)
		}
		all = all && level == All
		if level == None || i >= len(own) && i >= len(p.segments) || some && !all {
			break
		}
	}
	switch {
	case !some:
		return None
	case all:
		return All
	default:
		return Some
	}
}

// compare says how many of the segments that s stands for, each with suffix
// behind it, fit q. The segments of a [httprule.Rest] are free.
func compare(s httprule.Segment, suffix string, q segment) Level {
	switch q.kind {
	case free:
		return All
	case filled:
		if suffix != "" || s.Kind == httprule.One || s.Text != "" {
			return All
		}
		if s.Kind == httprule.Literal {
			return None
		}
		return Some
	case fixed:
	}
	text, ok := strings.CutSuffix(q.text, suffix)
	switch {
	case !ok:
		return None
	case s.Kind == httprule.Literal && s.Text == text:
		return All
	case s.Kind == httprule.Literal, s.Kind == httprule.One && text == "":
		return None
	default:
		return Some
	}
}

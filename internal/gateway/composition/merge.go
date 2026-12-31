// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package composition

import (
	"errors"
	"math"
	"net/http"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Merge rule failures (docs/architecture/03-data-plane.md "Merge rules");
// each fails its step with RZ-RT-015.
var (
	errTargetMissing = errors.New("composition: target is missing")
	errTargetPath    = errors.New("composition: target goes through a value that is not an object or array")
	errNotArray      = errors.New("composition: value is not an array, as collection needs")
	errNotObject     = errors.New("composition: value is not an object")
	errElement       = errors.New("composition: collection element is not an object")
)

// shape returns the value step st merges from a decoded body: the value
// at target (the whole body without one), which must be an array of
// objects with collection and an object without, with select and rename
// applied to the object or to each element. It changes the objects of tree
// where they are; what it takes beside them is reserved from b first.
func (st *step) shape(tree any, b jsonval.Budget) (any, error) {
	v := tree
	if st.target != nil {
		var err error
		if v, err = resolve(tree, st.target, b); err != nil {
			return nil, err
		}
	}
	if st.collection {
		arr, ok := v.([]any)
		if !ok {
			return nil, errNotArray
		}
		for _, e := range arr {
			obj, ok := e.(*jsonval.Object)
			if !ok {
				return nil, errElement
			}
			st.members(obj)
		}
		return arr, nil
	}
	obj, ok := v.(*jsonval.Object)
	if !ok {
		return nil, errNotObject
	}
	st.members(obj)
	return obj, nil
}

// members applies select to o (only the named members stay) and then rename
// (members renamed in place). A rename onto a name another kept member has keeps
// the later value in body order at the first one's position.
func (st *step) members(o *jsonval.Object) {
	if st.selects == nil && st.rename == nil {
		return
	}
	o.Rename(func(name string) (string, bool) {
		if st.selects != nil {
			if _, keep := st.selects[name]; !keep {
				return "", false
			}
		}
		if to, ok := st.rename[name]; ok {
			return to, true
		}
		return name, true
	})
}

// resolve returns the value at p in v under the reads of a transform path
// (docs/architecture/03-data-plane.md "Transform Policies", Paths): a
// segment names a member of an object or, when numeric, an index of an
// array. Without "*", a missing member or index is errTargetMissing; with
// one, the value is the array of the matches, in order, whose memory is
// reserved from b, a missing value matching nothing. A segment on a scalar,
// null included, a name on an array, or "*" on a value that is not an array is
// errTargetPath.
func resolve(v any, p jsonval.DotPath, b jsonval.Budget) (any, error) {
	if p.HasStar() {
		n := 0
		if err := collect(v, p, func(any) { n++ }); err != nil {
			return nil, err
		}
		if err := b.Reserve(jsonval.ArraySize(int64(n))); err != nil {
			return nil, err
		}
		out := make([]any, 0, n)
		return out, collect(v, p, func(match any) { out = append(out, match) })
	}
	for _, seg := range p {
		next, found, err := child(v, seg)
		switch {
		case err != nil:
			return nil, err
		case !found:
			return nil, errTargetMissing
		}
		v = next
	}
	return v, nil
}

// collect calls take with the matches of p in v, in order.
func collect(v any, p jsonval.DotPath, take func(match any)) error {
	if len(p) == 0 {
		take(v)
		return nil
	}
	seg := p[0]
	if seg.Star {
		arr, ok := v.([]any)
		if !ok {
			return errTargetPath
		}
		for _, e := range arr {
			if err := collect(e, p[1:], take); err != nil {
				return err
			}
		}
		return nil
	}
	next, found, err := child(v, seg)
	if err != nil || !found {
		return err
	}
	return collect(next, p[1:], take)
}

// child returns the value seg selects in v.
func child(v any, seg jsonval.DotSegment) (any, bool, error) {
	switch t := v.(type) {
	case *jsonval.Object:
		got, ok := t.Get(seg.Name)
		return got, ok, nil
	case []any:
		i, ok := seg.Index()
		if !ok {
			return nil, false, errTargetPath
		}
		if i >= len(t) {
			return nil, false, nil
		}
		return t[i], true, nil
	default:
		return nil, false, errTargetPath
	}
}

// merged returns the merged response of the executed steps that merge, in
// list order: each step's value under its group, or member by member at
// the top level, a later step winning a key at its first position. Failed
// optional steps are left out; a merge of none is {}. The body is capped
// by limits.maxResponseBodyBytes (RZ-RT-015 above it) and reserved from
// the buffer budget (RZ-RT-004), before it is written and until the caller
// closes it.
func (r *run) merged() (*snapshot.UpstreamResponse, error) {
	merged, n := make([]int, 0, len(r.res)), 0
	for i := range r.res {
		st, res := &r.c.steps[i], &r.res[i]
		if !res.executed || res.failed || !st.merges {
			continue
		}
		merged = append(merged, i)
		if st.group != "" {
			n++
			continue
		}
		obj, _ := res.contrib.(*jsonval.Object)
		n += obj.Len()
	}
	b := &heldBody{}
	b.acct.Bind(r.c.e.budget, body.Gate, r.o.Stripe)
	data, err := r.encode(merged, n, &b.acct)
	if err != nil {
		b.acct.ReleaseAll()
		switch {
		case errors.Is(err, body.ErrBudget):
			err = errcode.Wrap(CodeBudget, err)
		case errors.Is(err, jsonval.ErrOutputTooLarge):
			err = errcode.Errorf(CodeStepFailed, "merged body over limits.maxResponseBodyBytes (%d)", r.c.maxResponse)
		default:
			err = errcode.Errorf(CodeStepFailed, "write the merged body: %w", err)
		}
		return nil, r.composite(err)
	}
	b.data = data
	if len(merged) > 0 && r.c.mode == v1alpha1.CompositionModeSequential {
		// What merges may rest on a step that merges nothing.
		merged = r.counted()
	}
	return r.response(merged, b), nil
}

// response returns the merged response over the body b, whose caching is that of
// these steps.
func (r *run) response(steps []int, b *heldBody) *snapshot.UpstreamResponse {
	h := http.Header{
		"Content-Type":   {"application/json"},
		"Content-Length": {strconv.Itoa(len(b.data))},
	}
	SetCaching(h, r.o.X, r.parts(steps), r.c.e.clk.Now())
	if r.partial {
		h[headerPartial] = []string{"true"}
	}
	upstreamName, endpoint, attempts := r.last()
	return &snapshot.UpstreamResponse{
		Status: http.StatusOK, Header: h, Body: b, Partial: r.partial,
		Upstream: upstreamName, Endpoint: endpoint, Attempts: attempts,
	}
}

// encode returns the merge of the steps with these numbers as JSON, an object of
// n members or fewer. On success acct holds the bytes of the text and nothing else.
func (r *run) encode(steps []int, n int, acct *body.Account) ([]byte, error) {
	out, held, err := jsonval.NewObjectWithin(n, acct)
	if err != nil {
		return nil, err
	}
	for _, i := range steps {
		st, res := &r.c.steps[i], &r.res[i]
		if st.group != "" {
			out.Set(st.group, res.contrib)
			continue
		}
		obj, _ := res.contrib.(*jsonval.Object)
		for k := range obj.Len() {
			m := obj.At(k)
			out.Set(m.Name, m.Value)
		}
	}
	enc := jsonval.Encoder{Options: jsonval.EncodeOptions{Order: jsonval.OrderInsertion, Numbers: jsonval.NumbersVerbatim}}
	if limit := r.c.maxResponse; limit > 0 {
		enc.Options.MaxBytes = int(min(limit, math.MaxInt))
	}
	data, _, err := enc.Encode(out, acct)
	acct.Release(held)
	return data, err
}

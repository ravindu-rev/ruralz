// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"context"
	"fmt"
	"hash/maphash"
	"io"
	"strconv"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// representation returns the object by which t writes an entity, and makes it
// have each field once. The engine has one for each object type, and an
// object that a subgraph gave the name of an interface, for it has one type
// in place of that, would get all of them, each as a member of one name.
func representation(t *resolve.InputTemplate) (*resolve.Object, error) {
	if len(t.Segments) != 1 {
		return nil, fmt.Errorf("the engine writes an entity in %d parts", len(t.Segments))
	}
	r, ok := t.Segments[0].Renderer.(*resolve.GraphQLVariableResolveRenderer)
	if !ok {
		return nil, fmt.Errorf("the engine writes an entity by a %T", t.Segments[0].Renderer)
	}
	object, ok := r.Node.(*resolve.Object)
	if !ok {
		return nil, fmt.Errorf("the engine writes an entity as a %T", r.Node)
	}
	return object, tidy(object, true)
}

// counted writes for the engine what the request with the number says of an
// entity, and has the running count it.
type counted struct {
	resolve.VariableRenderer
	number int
}

// RenderVariable implements resolve.VariableRenderer. An object that it has an
// error for is not asked for. It has one for an object without a key, and for
// all once the operation has ended.
func (c *counted) RenderVariable(ctx context.Context, object *astjson.Value, out io.Writer) (err error) {
	of := runningIn(ctx)
	defer of.guard(&err)
	if err := ctx.Err(); err != nil {
		return err
	}
	t := of.tallyOf(c.number)
	t.one.Clear()
	if err := c.VariableRenderer.RenderVariable(ctx, object, t); err != nil && t.one.Err() == nil {
		return err
	}
	n, err := t.add()
	if err != nil {
		return of.end(err)
	}
	size := int64(len(t.one.Bytes()))
	if err := of.take(of.values, entityBytes+2*size, entityBytes); err != nil {
		return err
	}
	return t.name(n, out)
}

// tally has what a request says of the objects that it is for: each text once, and for
// how many objects of the result it is. The engine writes these texts for one object
// after the other, and asks for equal ones once. It gets the number of a text in the
// place of it, for it would have each some times over, in buffers that keep all arrays
// that they have outgrown and that serve the requests of others afterwards.
type tally struct {
	// one is the text that is written.
	one jsonval.Buffer
	// texts are those that differ, one after the other. The text n ends at ends[n],
	// and is for places[n] objects.
	texts  jsonval.Buffer
	ends   []int
	places []int64
	// numbers finds the number of a text by its hash.
	seed    maphash.Seed
	numbers map[uint64]int
	// digits is the last number that was written.
	digits []byte
}

// newTally returns a tally of nothing, whose texts take their memory from b.
func newTally(b jsonval.Budget) *tally {
	t := &tally{seed: maphash.MakeSeed(), numbers: map[uint64]int{}}
	t.one.Reset(b, 0)
	t.texts.Reset(b, 0)
	t.texts.Grow(512)
	return t
}

// Write implements io.Writer, for the text of an object.
func (t *tally) Write(p []byte) (int, error) {
	t.one.Append(p)
	return len(p), t.one.Err()
}

// text returns the text n.
func (t *tally) text(n int) []byte {
	from := 0
	if n > 0 {
		from = t.ends[n-1]
	}
	return t.texts.Bytes()[from:t.ends[n]]
}

// numberOf returns the number of a text, and whether there is one. Texts of one hash
// are compared, but only with the last.
func (t *tally) numberOf(text []byte) (hash uint64, n int, ok bool) {
	hash = maphash.Bytes(t.seed, text)
	n, ok = t.numbers[hash]
	return hash, n, ok && bytes.Equal(t.text(n), text)
}

// add counts the object whose text is written, and returns the number of the text. Its
// error is that of the memory for it.
func (t *tally) add() (int, error) {
	if err := t.one.Err(); err != nil {
		return 0, err
	}
	hash, n, ok := t.numberOf(t.one.Bytes())
	if !ok {
		t.texts.Append(t.one.Bytes())
		if err := t.texts.Err(); err != nil {
			return 0, err
		}
		n = len(t.ends)
		t.numbers[hash] = n
		t.ends = append(t.ends, len(t.texts.Bytes()))
		t.places = append(t.places, 0)
	}
	t.places[n]++
	return n, nil
}

// name writes the number n to out, or its text where the engine looks for that: it has
// no request for a null and for an object without a field.
func (t *tally) name(n int, out io.Writer) error {
	text := t.text(n)
	if string(text) != "null" && string(text) != "{}" {
		t.digits = strconv.AppendInt(t.digits[:0], int64(n), 10)
		text = t.digits
	}
	_, err := out.Write(text)
	return err
}

// takes returns for how many objects of the result the text n is among those that a
// request asks for. The engine compares what it has when its own hashes of that are the
// same, but only with the last, so a text can come twice: the first then is for all.
func (t *tally) takes(n int) int64 {
	places := t.places[n]
	t.places[n] = 0
	return max(1, places)
}

// drop gives back the memory of the texts.
func (t *tally) drop() {
	t.one.Drop()
	t.texts.Drop()
}

// named is the other way of name: it returns the number of what the engine has at the
// token first of s, or false for what it has from nobody.
func (t *tally) named(s *jsonval.Scanner, first jsonval.Token) (int, bool) {
	text := s.Bytes(first)
	if first.Kind == jsonval.KindObjectStart {
		if end, err := s.Next(); err != nil || end.Kind != jsonval.KindObjectEnd {
			return 0, false
		}
		text = []byte("{}")
	}
	if n, ok := jsonval.Integer(text); ok {
		return int(n), n >= 0 && n < int64(len(t.ends))
	}
	_, n, ok := t.numberOf(text)
	return n, ok
}

// under adds the paths of the field f and of all that is under it.
func under(paths map[string]bool, at string, f *resolve.Field) {
	at += "." + string(f.Name)
	paths[at] = true
	if o := objectOf(f.Value); o != nil {
		for _, f := range o.Fields {
			under(paths, at, f)
		}
	}
}

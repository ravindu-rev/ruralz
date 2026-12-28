// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"fmt"
	"hash/maphash"
	"io"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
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
	t.begin(out)
	if err := c.VariableRenderer.RenderVariable(ctx, object, t); err != nil {
		return err
	}
	// The engine has the text, and the request has it again.
	return of.take(of.values, entityBytes+2*t.end())
}

// tally counts for how many objects of the result a request is, by what it
// says of each of them. The engine writes that for one object after the other,
// and asks for equal ones once.
type tally struct {
	to     io.Writer
	bytes  int64
	text   maphash.Hash
	places map[uint64]int64
}

func newTally() *tally { return &tally{places: map[uint64]int64{}} }

// begin has t pass on to out what is written for an object.
func (t *tally) begin(out io.Writer) {
	t.to, t.bytes = out, 0
	t.text.Reset()
}

// Write implements io.Writer.
func (t *tally) Write(p []byte) (int, error) {
	t.bytes += int64(len(p))
	_, _ = t.text.Write(p)
	return t.to.Write(p)
}

// end counts the object, and returns how many bytes it has.
func (t *tally) end() int64 {
	t.places[t.text.Sum64()]++
	return t.bytes
}

// placesOf returns for how many objects of the result the text of one stands
// among those that a request asks for. The engine compares the texts when their
// own hashes are the same, but only with the last, so a text can come twice:
// the first then stands for all.
func (t *tally) placesOf(object []byte) int64 {
	hash := maphash.Bytes(t.text.Seed(), object)
	n := t.places[hash]
	t.places[hash] = 0
	return max(1, n)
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

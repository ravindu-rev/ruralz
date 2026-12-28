// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Path is where a Node sends an operation in a request that it words itself.
const Path = "/graphql"

// accepted is the Accept field of such a request: the media type that GraphQL over
// HTTP gives a result, and the one that services from before it write.
const accepted = gql.MediaTypeResult + ", " + gql.MediaTypeJSON + ";q=0.9"

// Sender sends a request that the Node has worded itself to one of a Route's
// Upstreams; *forward.Forwarder implements it.
type Sender interface {
	ForwardTo(ctx context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error)
}

// Variable is a variable of a fixed operation and the expression of its value.
type Variable struct {
	Name  string
	Value expr.Program
}

// FixedConfig is what a Route's graphql.operation is served with.
type FixedConfig struct {
	// Route is the Route's metadata.name.
	Route string
	// Operation is the document, Variables have an entry for each variable that
	// the Route gives a value, and Target is the place of the answer in the
	// result's data, nil for all of it.
	Operation *gql.Fixed
	Variables []Variable
	Target    jsonval.DotPath
	// Forward sends the request to one of the Route's Upstreams.
	Forward Sender
	// Engine runs the request as the one step of a composition.
	Engine *composition.Engine
	// Limits are the snapshot's effective limits.
	Limits snapshot.Limits
}

// NewFixed returns the Forwarder of a Route that answers each request with the
// result of one operation, which its Bundle holds. Its error is a variable that
// the operation does not declare, which validation refuses first.
func NewFixed(c FixedConfig) (*composition.Composition, error) {
	f, err := newFixed(&c)
	if err != nil {
		return nil, err
	}
	return c.Engine.Single(composition.Single{
		Route: c.Route, Leg: f, Method: http.MethodPost, Path: Path, Read: f.read, Limits: c.Limits,
	}), nil
}

// newFixed returns the one leg of the Forwarder that c describes.
func newFixed(c *FixedConfig) (*fixed, error) {
	var whole jsonval.Buffer
	c.Operation.WriteRequest(&whole, nil)
	f := &fixed{
		operation: c.Operation, variables: slices.Clone(c.Variables), target: c.Target, forward: c.Forward,
		bare: len(whole.Bytes()), most: gql.BudgetBytes(c.Limits.MaxRequestBodyBytes),
	}
	for _, v := range f.variables {
		if !f.operation.Declares(v.Name) {
			return nil, fmt.Errorf("graphql: the operation of Route %q declares no variable %q", c.Route, v.Name)
		}
		f.bare += len(v.Name) + len(`"":,`)
	}
	// Equal requests of clients become equal ones of the Node.
	slices.SortFunc(f.variables, func(a, b Variable) int { return strings.Compare(a.Name, b.Name) })
	return f, nil
}

// fixed words the request of a fixed operation and reads its result. It is
// immutable and safe for concurrent use.
type fixed struct {
	operation *gql.Fixed
	variables []Variable
	target    jsonval.DotPath
	forward   Sender
	// bare is how long a request is without the values of its variables, and most
	// how long these may be together.
	bare int
	most int64
}

var _ composition.Leg = (*fixed)(nil)

// Leg implements composition.Leg: it sends the operation, with the variables that
// the client's request o gives it, to one of the Route's Upstreams. Nothing else of
// the client's request goes there but the header fields that do not speak of its
// body, or of a response that the client has.
func (f *fixed) Leg(ctx context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error) {
	b, err := f.request(ctx, o.X)
	if err != nil {
		return nil, err
	}
	own := *o
	own.X = &outgoing{Exchange: o.X, header: outgoingHeader(o.X.Header(), len(b))}
	own.Body, own.Own, own.Trailer = ownBody(b), true, nil
	return f.forward.ForwardTo(ctx, &own, t)
}

// request returns the body of the request that the client's request x becomes,
// whose memory stays reserved until that is over.
func (f *fixed) request(ctx context.Context, x filter.Exchange) ([]byte, error) {
	values, err := f.values(ctx, x)
	if err != nil {
		return nil, err
	}
	var t jsonval.Buffer
	t.Reset(x, 0)
	defer t.Drop()
	t.Grow(f.bare)
	last := ""
	f.operation.WriteRequest(&t, func(t *jsonval.Buffer) { last, err = f.writeVariables(t, x, values) })
	if err == nil {
		var b []byte
		if b, _, err = t.Take(); err == nil {
			return b, nil
		}
	}
	switch {
	case errors.Is(err, filter.ErrBudget):
		return nil, errcode.Wrap(body.CodeBudget, err)
	case errors.Is(err, jsonval.ErrOutputTooLarge):
		return nil, errcode.Errorf(gql.CodeTooLarge, "variable %s: the variables take more than %d bytes: %w", last, f.most, err)
	default:
		return nil, errcode.Errorf(gql.CodeResult, "variable %s: %w", last, err)
	}
}

// values evaluates the variables over the client's request x as its Policies have
// left it.
func (f *fixed) values(ctx context.Context, x filter.Exchange) ([]expr.Text, error) {
	values := make([]expr.Text, len(f.variables))
	for i := range f.variables {
		name := f.variables[i].Name
		v, err := f.variables[i].Value.EvalValue(x.Vars())
		if err != nil {
			return nil, unknownValue(ctx, x, name, err)
		}
		text, ok := v.(expr.Text)
		if !ok {
			return nil, errcode.Errorf(gql.CodeResult, "variable %s: a %T has no JSON form", name, v)
		}
		values[i] = text
	}
	return values, nil
}

// unknownValue returns the error of a request that has no value for the variable
// name because of err. A body that is too large to be read as JSON, or for which
// the Node has no memory left, is no fault of the expression.
func unknownValue(ctx context.Context, x filter.Exchange, name string, err error) error {
	code := gql.CodeResult
	if e := (*expr.EvalError)(nil); errors.As(err, &e) && e.Kind == expr.KindBody {
		switch _, why := x.Message().Decoded(ctx); {
		case errors.Is(why, filter.ErrBudget):
			code = body.CodeBudget
		case errors.Is(why, filter.ErrTooLarge):
			code = gql.CodeTooLarge
		default:
		}
	}
	return errcode.Errorf(code, "variable %s: %w", name, err)
}

// writeVariables writes the JSON object of the variables with these values to t.
// Where one has no JSON text, or they are longer than f.most together, err says why
// and last which one it is.
func (f *fixed) writeVariables(t *jsonval.Buffer, x filter.Exchange, values []expr.Text) (last string, err error) {
	room := int(min(f.most, math.MaxInt))
	t.AppendByte('{')
	for i, v := range values {
		if i > 0 {
			t.AppendByte(',')
		}
		// A name of GraphQL has no character that JSON escapes.
		last = f.variables[i].Name
		t.AppendByte('"')
		t.AppendText(last)
		t.AppendText(`":`)
		start := len(t.Bytes())
		t.Fill(func(dst []byte, _ int) (int, error) {
			n, err := v.PutJSON(dst, room, x)
			if err == nil && n > room {
				err = jsonval.ErrOutputTooLarge
			}
			return n, err
		})
		if err := t.Err(); err != nil {
			return last, err
		}
		room -= len(t.Bytes()) - start
	}
	t.AppendByte('}')
	return last, t.Err()
}

// read returns the answer to the client in the result b of the operation
// (composition.Single.Read).
func (f *fixed) read(b []byte, m jsonval.Budget) (composition.Answer, error) {
	r, err := gql.ReadResult(b, f.target, m)
	if err != nil {
		return composition.Answer{}, err
	}
	return composition.Answer{Value: r.Value, Held: r.Held, Partial: r.Partial}, nil
}

// outgoing is the client's request as the leg of a request that the Node has worded
// itself knows it: with the header fields of the latter.
type outgoing struct {
	filter.Exchange
	header http.Header
}

// Header returns the header fields that the leg sends.
func (x *outgoing) Header() http.Header { return x.header }

// outgoingHeader returns the header fields of a request with an operation of n
// bytes for a client's request with the fields client: these without the ones about
// the client's own body, which stays behind, and about a response that the client
// has or wants a part of, which is none of the Upstream's.
func outgoingHeader(client http.Header, n int) http.Header {
	h := make(http.Header, len(client)+3)
	for k, vs := range client {
		h[k] = vs[:len(vs):len(vs)]
	}
	for _, k := range [...]string{
		"Content-Encoding", "Content-Language", "Content-Location", "Content-Range",
		"Content-Digest", "Repr-Digest", "Digest", "Content-Md5",
		"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range", "Range",
	} {
		delete(h, k)
	}
	h["Content-Type"] = []string{gql.MediaTypeJSON}
	h["Content-Length"] = []string{strconv.Itoa(n)}
	h["Accept"] = []string{accepted}
	return h
}

// ownBody is the body of a request that the Node has worded itself.
type ownBody []byte

var _ snapshot.RequestBody = ownBody(nil)

// ContentLength implements snapshot.RequestBody.
func (b ownBody) ContentLength() int64 { return int64(len(b)) }

// Replayable implements snapshot.RequestBody.
func (ownBody) Replayable() bool { return true }

// Open implements snapshot.RequestBody.
func (b ownBody) Open() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }

// Buffered implements snapshot.RequestBody.
func (b ownBody) Buffered() []byte { return b }

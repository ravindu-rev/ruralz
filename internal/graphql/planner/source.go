// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/httpclient"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// hostEnd is the end of the host in the URL of each request, after the place
// of the subgraph among those of the supergraph. No such host exists.
const hostEnd = ".subgraph.invalid"

// urlOf returns the URL of the requests to the subgraph at the place i.
func urlOf(i int) string { return "http://" + strconv.Itoa(i) + hostEnd + "/" }

// Leg is how the requests of a plan reach one subgraph. Each request and each
// subscription is of one operation, and has a context below that of the call
// that runs it, with the values that the caller gave that: no answer goes to
// another operation, be it the same with the same variables. So a Leg may send
// what is the client's own, such as credentials, and has to for each request
// anew.
type Leg struct {
	// Transport sends the queries and the mutations: a POST for each request
	// of the plan, with a body of application/json. Their URL only tells the
	// subgraphs apart, RequestOf what is asked, and Mutates whether that changes
	// anything. The transport sends them to the Upstream, at the path of the
	// Subgraph. An error of it that has a registered code gives that to the client.
	//
	// It returns the answer decoded, and as a stream: the bytes are taken from
	// the memory of the result as they are read, so the transport neither
	// bounds nor reserves them. Once there is no more of that, the context of
	// all requests of the operation is over.
	//
	// Requests that need nothing of each other come at one time, from
	// goroutines of the engine. A panic ends the operation, as one of the call
	// that runs it.
	Transport http.RoundTripper
	// Subscribe opens a subscription of its own by the JSON object request,
	// which has the members of a GraphQL request, and calls next for each
	// result, a JSON object, one after the other. It holds the memory of a
	// result until next returns. It returns once the subscription has ended
	// and next has returned: nil where the subgraph completed it, an *Errors
	// where the subgraph ended it with errors, and the error of next, at once,
	// where that has one. With nil the subgraph takes no subscriptions.
	Subscribe func(ctx context.Context, request []byte, next func(result []byte) error) error
}

// source is one request of a plan. It stands where the engine has a data
// source of its own, so that Ruralz alone sends requests and reads answers.
// What a subgraph says of its errors is kept beside the engine, in the running
// that the context has, and the engine gets the data with a mark.
type source struct {
	// graph is the place of the subgraph, and number that of the request
	// among those for a result. The one that opens a subscription has none.
	graph, number int
	// at is the way in the result to the objects that the request is for, and
	// gives are the response keys of the fields that it asks for there. fault
	// is what the engine takes for its error about an object that has none of
	// them, 0 where it has no error for that.
	at    []level
	gives []string
	fault int64
	// head and foot write the body. Between them stand the objects of a
	// request that has entities set: it asks for them by _entities, and says
	// of them what others have answered. needs are the numbers of these
	// requests, and of those that they need themselves. mutates is set where the
	// request is a mutation.
	head, foot        []part
	entities, mutates bool
	needs             []int
}

// level is a step on the way to objects in a result: the response key of a
// field that has an object, or a list of them.
type level struct {
	key  string
	list bool
}

// answer is what a request came to beside its data.
type answer struct {
	// errors is the list of the errors that the subgraph has sent, a JSON
	// text, nil for none.
	errors []byte
	// failed says why there is no GraphQL result from the subgraph, nil
	// where there is one.
	failed *graphql.Error
}

// bad reports whether a value may be missing in the answer for an error.
func (a answer) bad() bool { return a.errors != nil || a.failed != nil }

// The messages for a request to a subgraph that has failed.
const (
	messageNoAnswer = "a subgraph did not answer"
	messageStatus   = "a subgraph answered with an error"
	messageNoResult = "a subgraph answered with no GraphQL result"
)

var (
	errNoTransport = errors.New("the subgraph has no transport")
	errNoAnswer    = errors.New("the transport has neither an answer nor an error")
	errFiles       = errors.New("no request has files")
)

// LoadWithFiles implements resolve.DataSource. Nothing asks for it.
func (*source) LoadWithFiles(context.Context, http.Header, []byte, []*httpclient.FileUpload) ([]byte, error) {
	return nil, errFiles
}

// Load implements resolve.DataSource: it sends the request, for the objects in
// the JSON list objects where it is one for entities, and returns the data of
// the answer. Where there are errors, or no answer, the engine gets one error
// in their place, whose message is a mark with the number of the request. So
// no text of a subgraph is ever among those of the engine.
//
// It has an error only once the operation has ended. The engine skips what
// needs a request with an error, such as a later field of a mutation, and does
// not say so.
func (s *source) Load(ctx context.Context, _ http.Header, objects []byte) (out []byte, err error) {
	of := runningIn(ctx)
	defer of.guard(&err)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	got, a := s.ask(ctx, of, objects)
	// The memory for the errors that the engine writes is held before it begins with
	// them, by a lookout.
	if err := of.take(of.values, adding(got.takes, got.lost, s.fault), got.takes); err != nil {
		return nil, err
	}
	head := `{"data":`
	switch {
	case a.bad():
		of.answers[s.number] = a
		head = `{"errors":[{"message":"` + markOf(s.number) + `"}],"data":`
	case got.alone:
		return got.text, nil
	default:
	}
	data := got.data
	if data == nil {
		data = []byte("null")
	}
	size := len(head) + len(data) + 1
	if err := of.take(of.values, int64(size), jsonval.AllocSize(int64(size), false)); err != nil {
		return nil, err
	}
	out = append(append(make([]byte, 0, size), head...), data...)
	return append(out, '}'), nil
}

// markSign begins the messages that stand for a request. None of the engine's
// own begins so.
const markSign = "@"

// markOf returns the message for the request with the number n.
func markOf(n int) string { return markSign + strconv.Itoa(n) }

// ask sends the request by the Leg of its subgraph, and returns the GraphQL
// result of the answer, with what there is beside its data.
//
// No subgraph is told that a value is null where it may be missing for an
// error, for a service would work out a wrong value from that. So the request
// does without the objects that have a null then, and their fields have no
// value.
func (s *source) ask(ctx context.Context, of *running, objects []byte) (sent, answer) {
	lost := int64(1)
	fail := func(code, message string, err error) (sent, answer) {
		return sent{lost: lost}, answer{failed: &graphql.Error{Code: code, Message: message, Cause: err}}
	}
	body, asked, err := s.body(of, objects)
	if err != nil {
		return fail(graphql.CodeResult, messageNoAnswer, err)
	}
	if asked != nil {
		lost = asked.all
		if len(asked.places) == 0 {
			return asked.none(), answer{}
		}
	}
	status, text, err := of.send(ctx, s, body)
	if err != nil {
		code, ok := errcode.CodeOf(err)
		if !ok {
			code = graphql.CodeResult
		}
		return fail(code, messageNoAnswer, err)
	}
	got, err := resultIn(text)
	if err == nil && got.data != nil && asked != nil {
		// Where objects are left out the data is written anew.
		if err := of.take(of.values, 0, asked.anew(got.data)); err != nil {
			return fail(graphql.CodeResult, messageNoAnswer, err)
		}
		if err = asked.fit(&got); err != nil && got.errors != nil {
			// The errors of the subgraph say why there are no such entities.
			got.data, err = nil, nil
		}
	}
	if err == nil && got.data == nil {
		if got.errors == nil {
			err = errNoResult
		}
		got.takes, got.lost = 0, lost
	}
	switch {
	case err == nil:
		// A subgraph may answer with its errors under any status.
		return got, answer{errors: got.errors}
	case status < 200 || status > 299:
		return fail(graphql.CodeUpstream, messageStatus, fmt.Errorf("the answer has the status %d", status))
	default:
		return fail(graphql.CodeResult, messageNoResult, fmt.Errorf("the answer is no GraphQL result: %w", err))
	}
}

// body returns the body of the request with the objects, and for one that is
// for entities which of them it asks for. No other request has its memory: a
// transport may still send it once it has the answer, for a service can answer
// before it has read all.
func (s *source) body(of *running, objects []byte) ([]byte, *entities, error) {
	own := lengthOf(s.head, of.variables) + lengthOf(s.foot, of.variables)
	size := own
	var asked *entities
	if s.entities {
		var err error
		if asked, err = entitiesOf(objects, of.short(s), of.tallyOf(s.number)); err != nil {
			return nil, nil, err
		}
		size += asked.length()
	}
	// The Budget of the request has the memory for what it says itself.
	if err := of.take(of.values, 0, jsonval.AllocSize(size, false)-own); err != nil {
		return nil, nil, err
	}
	body := write(make([]byte, 0, size), s.head, of.variables)
	if asked != nil {
		body = asked.write(body)
		of.tallies[s.number].drop()
		asked.of, of.tallies[s.number] = nil, nil
	}
	return write(body, s.foot, of.variables), asked, nil
}

// posted is the body of a request to a subgraph, which a transport reads or
// takes whole by RequestOf.
type posted struct {
	bytes.Reader
	of   *source
	text []byte
}

// newPosted returns the body text of the request s.
func newPosted(s *source, text []byte) *posted {
	p := &posted{of: s, text: text}
	p.Reset(text)
	return p
}

// Close implements io.Closer.
func (*posted) Close() error { return nil }

// RequestOf returns, of a request that a Leg.Transport was given, its place among
// the requests of the plan, from 0, and its body, which nobody may change. A
// request stands after those that it needs, and has the same place whenever the
// plan runs, whichever is sent first. For any other request the place is -1.
func RequestOf(r *http.Request) (number int, body []byte) {
	if p, ok := r.Body.(*posted); ok {
		return p.of.number, p.text
	}
	return -1, nil
}

// Mutates reports whether a request that a Leg.Transport was given is a mutation, which
// a subgraph must not get twice. Every request of a query is a query, and so is one of a
// mutation for what its fields say of entities.
func Mutates(r *http.Request) bool {
	p, ok := r.Body.(*posted)
	return ok && p.of.mutates
}

// send sends the request s with the body to its subgraph, and returns the status
// and the body of the answer.
func (r *running) send(ctx context.Context, s *source, body []byte) (int, []byte, error) {
	by := r.planner.legs[s.graph].Transport
	if by == nil {
		return 0, nil, errNoTransport
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, urlOf(s.graph), newPosted(s, body))
	if err != nil {
		return 0, nil, err
	}
	request.ContentLength = int64(len(body))
	request.GetBody = func() (io.ReadCloser, error) { return newPosted(s, body), nil }
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")
	answer, err := by.RoundTrip(request)
	if err != nil {
		return 0, nil, err
	}
	if answer == nil {
		return 0, nil, errNoAnswer
	}
	if answer.Body == nil {
		return answer.StatusCode, nil, nil
	}
	text, err := r.read(answer.Body)
	if no := answer.Body.Close(); err == nil {
		err = no
	}
	return answer.StatusCode, text, err
}

// read reads the body of an answer. Its bytes are counted as they come in what
// all answers may have together, and read into memory that is there for them.
func (r *running) read(body io.Reader) ([]byte, error) {
	var text jsonval.Buffer
	text.Reset(share{r, r.texts}, 0)
	text.Grow(512)
	for {
		var n int
		var err error
		text.Extend(1, func(dst []byte) ([]byte, error) {
			n, err = body.Read(dst[len(dst):cap(dst)])
			return dst[:len(dst)+n], nil
		})
		if lack := text.Err(); lack != nil {
			return nil, r.end(lack)
		}
		if past := r.take(r.texts, int64(n), 0); past != nil {
			return nil, past
		}
		switch {
		case errors.Is(err, io.EOF):
			r.mu.Lock()
			defer r.mu.Unlock()
			r.longest = max(r.longest, int64(len(text.Bytes())))
			return text.Bytes(), nil
		case err != nil:
			return nil, err
		default:
		}
	}
}

// sent is a GraphQL result as a subgraph has sent it, in an answer or as an
// event.
type sent struct {
	// text is all of it. data is the object of its data, nil for null, and
	// errors the list of its errors, nil for an empty one.
	text, data, errors []byte
	// alone is set where it has data and no other member, so that the engine
	// can have the text as it is.
	alone bool
	// takes is how many bytes the engine takes for the data, and lost how many
	// objects of the result have nothing of it, for an error or because the
	// subgraph knows none.
	takes, lost int64
}

var (
	errNoResult = errors.New("it is no JSON object with data or errors")
	errNoData   = errors.New("its data is no JSON object")
	errNoErrors = errors.New("its errors are no list")
)

// maxNesting is how deep the objects and lists in an answer or an event may
// nest (target). The engine reads no more than 299 of them.
const maxNesting = 256

// resultIn reads a GraphQL result.
func resultIn(text []byte) (sent, error) {
	how := reading()
	how.MaxDepth = maxNesting
	s := jsonval.NewScanner(text, how)
	open, err := s.Next()
	if err != nil {
		return sent{}, err
	}
	if open.Kind != jsonval.KindObjectStart {
		return sent{}, errNoResult
	}
	got, count, found := sent{text: text}, 0, false
	for {
		name, err := s.Next()
		if errors.Is(err, io.EOF) {
			if !found {
				return sent{}, errNoResult
			}
			got.alone = count == 1 && got.data != nil
			return got, nil
		}
		if err != nil {
			return sent{}, err
		}
		if name.Kind != jsonval.KindName {
			// The end of the object, which nothing but spaces may follow.
			continue
		}
		count++
		is := func(member string) bool { return isName(s, name, member) }
		first, err := s.Next()
		if err != nil {
			return sent{}, err
		}
		value, takes, err := weighed(s, text, first)
		if err != nil {
			return sent{}, err
		}
		switch {
		case is("data") && first.Kind == jsonval.KindObjectStart:
			got.data, got.takes, found = value, takes, true
		case is("errors") && first.Kind == jsonval.KindArrayStart:
			if got.errors, found = nil, true; len(within(value)) > 0 {
				got.errors = value
			}
		case is("data") && first.Kind != jsonval.KindNull:
			return sent{}, errNoData
		case is("errors") && first.Kind != jsonval.KindNull:
			return sent{}, errNoErrors
		case is("data"):
			got.data, got.takes, found = nil, 0, true
		default:
		}
	}
}

// isName reports whether the name t that s has read is member. A name can be as long
// as an answer, so none is copied for that.
func isName(s *jsonval.Scanner, t jsonval.Token, member string) bool {
	raw := s.Bytes(t)
	return jsonval.TextIs(raw[1:len(raw)-1], member)
}

// reading returns how the JSON texts of subgraphs are read: a member may stand
// twice, as other readers take it, and nothing else is out of the grammar.
func reading() jsonval.ScanOptions {
	return jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true}
}

// valueOf returns the text of the value in text that begins with the token
// first, the last that s has read, and has s read to its end.
func valueOf(s *jsonval.Scanner, text []byte, first jsonval.Token) ([]byte, error) {
	value, _, err := weighed(s, text, first)
	return value, err
}

// weighed is valueOf, and returns with the text how many bytes the engine
// takes for the value.
func weighed(s *jsonval.Scanner, text []byte, first jsonval.Token) ([]byte, int64, error) {
	takes, end := weightOf(first), first.End
	if first.Kind == jsonval.KindObjectStart || first.Kind == jsonval.KindArrayStart {
		for around := s.Depth() - 1; s.Depth() > around; {
			t, err := s.Next()
			if err != nil {
				return nil, 0, err
			}
			takes += weightOf(t)
		}
		end = s.Offset()
	}
	// The engine has a copy of the text too.
	return text[first.Offset:end], takes + int64(end-first.Offset), nil
}

// within returns what is between the brackets of a list.
func within(list []byte) []byte { return trimmed(list[1 : len(list)-1]) }

// trimmed returns text without the spaces around it.
func trimmed(text []byte) []byte { return bytes.Trim(text, " \t\r\n") }

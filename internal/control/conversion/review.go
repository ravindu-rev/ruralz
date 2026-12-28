// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// What a ConversionReview of the API server says of itself.
const (
	reviewVersion = "apiextensions.k8s.io/v1"
	reviewKind    = "ConversionReview"
)

// errMalformed is a request that no answer of the contract can name: it is no
// ConversionReview, or it has no uid.
var errMalformed = errors.New("the request is not a ConversionReview of " + reviewVersion)

// review is a ConversionReview request. Its texts alias the request's body.
type review struct {
	// uid is the text of the request's uid, a JSON string.
	uid []byte
	// target is the apiVersion the API server wants.
	target string
	// objects are the objects to convert, at most the reader's bound of
	// them, and count is how many the request holds.
	objects []object
	count   int
	// fault is what the request does not say as the contract has it.
	fault string
}

// object is one object of a review.
type object struct {
	// text is the object's JSON.
	text                              []byte
	apiVersion, kind, namespace, name string
}

// label names the object in a message: its kind, and its name with its
// namespace. index stands for the name of one without any.
func (o object) label(index int) string {
	kind, name := clip(o.kind, maxName), clip(o.name, maxName)
	if kind == "" {
		kind = "object"
	}
	if name == "" {
		return kind + " number " + strconv.Itoa(index+1) + " of the request"
	}
	if o.namespace != "" {
		name = clip(o.namespace, maxName) + "/" + name
	}
	return kind + " " + name
}

// maxName is how much of a name a message holds. Kubernetes has none longer.
const maxName = 253

// clip shortens s to at most limit bytes at a character's end.
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const more = "..."
	return strings.ToValidUTF8(s[:limit-len(more)], "") + more
}

// readReview reads a ConversionReview request and at most limit of its
// objects. It takes members the contract does not name, and the empty
// response that the API server sends along. What it needs has to be there
// once: a second one would leave open which one counts. A request that is not
// as the contract has it and still names its uid comes back with a fault; the
// error, for any other one, is errMalformed.
//
// One pass over the text reads all of it, and it takes no memory that grows
// with a value it does not need.
func readReview(body []byte, limit int) (review, error) {
	r := reader{s: jsonval.NewScanner(body, jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true})}
	var version, kind string
	requested := false
	top, err := r.next()
	if err != nil {
		return review{}, err
	}
	if err := r.members(top, "the review", members{
		"apiVersion": r.into(&version, "apiVersion"),
		"kind":       r.into(&kind, "kind"),
		"request": func(t jsonval.Token) error {
			requested = true
			return r.request(t, limit)
		},
	}); err != nil {
		return review{}, err
	}
	if _, err := r.s.Next(); !errors.Is(err, io.EOF) {
		return review{}, fmt.Errorf("%w: %w", errMalformed, err)
	}
	if r.rv.fault == "" && !requested {
		r.rv.fault = "it has no request"
	}
	if len(r.rv.uid) > 0 && version == reviewVersion && kind == reviewKind {
		return r.rv, nil
	}
	switch {
	case version != reviewVersion || kind != reviewKind:
		return review{}, fmt.Errorf("%w: it is %s %s", errMalformed, strconv.Quote(clip(version, maxName)), strconv.Quote(clip(kind, maxName)))
	case r.rv.fault != "":
		return review{}, fmt.Errorf("%w: %s", errMalformed, r.rv.fault)
	default:
		return review{}, fmt.Errorf("%w: request.uid is missing", errMalformed)
	}
}

// reader reads the parts of a review off a scanner. Its errors are texts that
// are no JSON; what is JSON and not as the contract has it is the review's
// fault, of which the first one counts.
type reader struct {
	s  *jsonval.Scanner
	rv review
}

// members are the functions of the members an object is read for. Each gets
// the first token of the member's value and reads the rest of it.
type members map[string]func(jsonval.Token) error

func (r *reader) fault(format string, args ...any) {
	if r.rv.fault == "" {
		r.rv.fault = fmt.Sprintf(format, args...)
	}
}

// next returns the next token.
func (r *reader) next() (jsonval.Token, error) {
	t, err := r.s.Next()
	if err != nil {
		return t, fmt.Errorf("%w: %w", errMalformed, err)
	}
	return t, nil
}

// skip reads the rest of the value that starts with t.
func (r *reader) skip(t jsonval.Token) error {
	if t.Kind != jsonval.KindObjectStart && t.Kind != jsonval.KindArrayStart {
		return nil
	}
	for depth := r.s.Depth(); r.s.Depth() >= depth; {
		if _, err := r.next(); err != nil {
			return err
		}
	}
	return nil
}

// members reads the object that starts with t: the members of known, each of
// which it may have once, and no other.
func (r *reader) members(t jsonval.Token, what string, known members) error {
	if t.Kind != jsonval.KindObjectStart {
		r.fault("%s is no object", what)
		return r.skip(t)
	}
	seen := make(map[string]bool, len(known))
	for {
		t, err := r.next()
		if err != nil || t.Kind == jsonval.KindObjectEnd {
			return err
		}
		name := r.s.Text(t)
		if t, err = r.next(); err != nil {
			return err
		}
		read := known[name]
		if read != nil && seen[name] {
			r.fault("%s has two members %s", what, name)
			read = nil
		}
		if read == nil {
			read = r.skip
		} else {
			seen[name] = true
		}
		if err := read(t); err != nil {
			return err
		}
	}
}

// into returns the function of a member that is a string and goes to out.
func (r *reader) into(out *string, what string) func(jsonval.Token) error {
	return func(t jsonval.Token) error {
		if t.Kind != jsonval.KindString {
			r.fault("%s is no string", what)
			return r.skip(t)
		}
		*out = r.s.Text(t)
		return nil
	}
}

// request reads the request that starts with t.
func (r *reader) request(t jsonval.Token, limit int) error {
	return r.members(t, "request", members{
		"uid": func(t jsonval.Token) error {
			if t.Kind != jsonval.KindString || t.End-t.Offset <= len(`""`) {
				r.fault("request.uid is no name")
				return r.skip(t)
			}
			r.rv.uid = r.s.Bytes(t)
			return nil
		},
		"desiredAPIVersion": r.into(&r.rv.target, "request.desiredAPIVersion"),
		"objects": func(t jsonval.Token) error {
			switch t.Kind {
			case jsonval.KindNull:
				return nil
			case jsonval.KindArrayStart:
				return r.objects(limit)
			default:
				r.fault("request.objects is no list")
				return r.skip(t)
			}
		},
	})
}

// objects reads the elements of request.objects, whose start is read.
func (r *reader) objects(limit int) error {
	for {
		t, err := r.next()
		if err != nil || t.Kind == jsonval.KindArrayEnd {
			return err
		}
		index := r.rv.count
		if r.rv.count++; r.rv.count > limit {
			if err := r.skip(t); err != nil {
				return err
			}
			continue
		}
		o, err := r.object(t, "request.objects["+strconv.Itoa(index)+"]")
		if err != nil {
			return err
		}
		r.rv.objects = append(r.rv.objects, o)
	}
}

// object reads the object that starts with t. Only what names it is read:
// what else it says is the converter's.
func (r *reader) object(t jsonval.Token, what string) (object, error) {
	var o object
	err := r.members(t, what, members{
		"apiVersion": r.into(&o.apiVersion, what+".apiVersion"),
		"kind":       r.into(&o.kind, what+".kind"),
		"metadata": func(t jsonval.Token) error {
			return r.members(t, what+".metadata", members{
				"name":      r.into(&o.name, what+".metadata.name"),
				"namespace": r.into(&o.namespace, what+".metadata.namespace"),
			})
		},
	})
	o.text = r.s.Bytes(jsonval.Token{Offset: t.Offset, End: r.s.Offset()})
	return o, err
}

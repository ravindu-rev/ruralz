// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// entities are the objects that a request asks a subgraph for by _entities.
type entities struct {
	// of has their texts, and asked the numbers of those that the request has.
	of    *tally
	asked []int
	// out says of each that the engine asks for whether the request does
	// without it, and is nil where it does without none.
	out []bool
	// places has for each of the others how many objects of the result it
	// stands for, and all is how many all of them stand for, with those that
	// are out.
	places []int64
	all    int64
}

// entitiesOf returns the objects of list, a JSON list that the engine has written, by
// the names that they have in count. With without, those that have a null stay out.
func entitiesOf(list []byte, without bool, count *tally) (*entities, error) {
	s := jsonval.NewScanner(list, reading())
	if first, err := s.Next(); err != nil || first.Kind != jsonval.KindArrayStart {
		return nil, errInput
	}
	e, object := &entities{of: count}, jsonval.NewScanner(nil, reading())
	for {
		first, err := s.Next()
		if err != nil {
			return nil, errInput
		}
		if first.Kind == jsonval.KindArrayEnd {
			return e, nil
		}
		n, ok := count.named(s, first)
		if !ok {
			return nil, errInput
		}
		places := count.takes(n)
		e.all += places
		if without {
			object.Reset(count.text(n), reading())
			null := hasNull(object)
			e.out = append(e.out, null)
			if null {
				continue
			}
		}
		e.asked = append(e.asked, n)
		e.places = append(e.places, places)
	}
}

// hasNull reports whether there is a null in what s reads.
func hasNull(s *jsonval.Scanner) bool {
	for {
		if t, err := s.Next(); err != nil || t.Kind == jsonval.KindNull {
			return err == nil
		}
	}
}

// length returns how many bytes write adds.
func (e *entities) length() int64 {
	size := max(0, len(e.asked)-1)
	for _, n := range e.asked {
		size += len(e.of.text(n))
	}
	return int64(size)
}

// write adds the objects to dst, with commas between them.
func (e *entities) write(dst []byte) []byte {
	for i, n := range e.asked {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, e.of.text(n)...)
	}
	return dst
}

// none returns the result for a request that no object is left of.
func (e *entities) none() sent {
	got := sent{data: []byte(`{"_entities":[]}`)}
	_ = e.fit(&got)
	return got
}

var errNoEntities = errors.New("its data has no entities")

// anew returns what fit takes to write the data of an answer anew: nothing where no
// object is left out.
func (e *entities) anew(data []byte) int64 {
	if e.out == nil {
		return 0
	}
	return jsonval.AllocSize(int64(e.size(data)), false)
}

// size returns the most bytes that data has with a null for each object that was left
// out.
func (e *entities) size(data []byte) int { return len(data) + len("null,")*len(e.out) }

// fit makes the data that answers the request into what the engine has asked
// for, with a null for each object that was left out. The error says that there
// are others than those that the request has.
//
// What the engine takes for an entity is counted for each object of the result
// that it stands for, as if all had values of their own. The engine has the
// values once, but goes through them for each of the objects, and a list in one
// entity can have the next by the thousand, which has such a list too.
func (e *entities) fit(got *sent) error {
	s := jsonval.NewScanner(got.data, reading())
	first, err := s.Next()
	if err != nil {
		return err
	}
	var texts [][]byte
	n, found := 0, false
	takes, lost := weightOf(first), e.all
	err = members(s, func(name, first jsonval.Token) error {
		takes = adding(takes, 1, weightOf(name))
		if first.Kind != jsonval.KindArrayStart || found || !isName(s, name, "_entities") {
			_, bytes, err := weighed(s, got.data, first)
			takes = adding(takes, 1, bytes)
			return err
		}
		found = true
		takes = adding(takes, 1, weightOf(first))
		return items(s, func(first jsonval.Token) error {
			text, bytes, err := weighed(s, got.data, first)
			if n++; err != nil || n > len(e.places) {
				return err
			}
			places := e.places[n-1]
			takes = adding(takes, places, bytes)
			if first.Kind != jsonval.KindNull {
				lost -= places
			}
			if e.out != nil {
				texts = append(texts, text)
			}
			return nil
		})
	})
	switch {
	case err != nil:
		return err
	case !found:
		return errNoEntities
	case n != len(e.places):
		return fmt.Errorf("it has %d entities for the %d of the request", n, len(e.places))
	default:
	}
	if e.out != nil {
		got.data, got.alone = e.whole(texts, e.size(got.data)), false
	}
	got.takes, got.lost = takes, lost
	return nil
}

// whole returns the data of an answer that has the entities in texts, with a null for
// each object that was left out. That is size bytes long at most.
func (e *entities) whole(texts [][]byte, size int) []byte {
	out := append(make([]byte, 0, size), `{"_entities":[`...)
	for i, left := range e.out {
		if i > 0 {
			out = append(out, ',')
		}
		if left {
			out = append(out, "null"...)
			continue
		}
		out = append(out, texts[0]...)
		texts = texts[1:]
	}
	return append(out, "]}"...)
}

// items calls each for the values of the list whose bracket s has read last,
// with the first token of the value, which each has s read to its end.
func items(s *jsonval.Scanner, each func(first jsonval.Token) error) error {
	for {
		first, err := s.Next()
		if err != nil || first.Kind == jsonval.KindArrayEnd {
			return err
		}
		if err := each(first); err != nil {
			return err
		}
	}
}

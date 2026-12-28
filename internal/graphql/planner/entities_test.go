// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
)

// mustEntities returns the objects of list as the entities of a request, with the text
// that the request has once they are added to head. The engine has written each of the
// texts in written for one object of the result, or those of list where there are none,
// and has what the tally has called them.
func mustEntities(t *testing.T, head, list string, without bool, written ...string) (string, *entities) {
	t.Helper()
	var objects []json.RawMessage
	if err := json.Unmarshal([]byte(list), &objects); err != nil {
		t.Fatal(err)
	}
	if written == nil {
		for _, text := range objects {
			written = append(written, string(text))
		}
	}
	count, names := newTally(memory()), map[string]string{}
	for _, text := range written {
		count.one.Clear()
		for _, b := range []byte(text) {
			if _, err := count.Write([]byte{b}); err != nil {
				t.Fatal(err)
			}
		}
		n, err := count.add()
		if err != nil {
			t.Fatal(err)
		}
		var name strings.Builder
		if err := count.name(n, &name); err != nil {
			t.Fatal(err)
		}
		names[text] = name.String()
	}
	for i, text := range objects {
		objects[i] = json.RawMessage(names[string(text)])
	}
	named, err := json.Marshal(objects)
	if err != nil {
		t.Fatal(err)
	}
	e, err := entitiesOf(named, without, count)
	if err != nil {
		t.Fatalf("entitiesOf(%s) for %s = %v", named, list, err)
	}
	body := e.write([]byte(head))
	if added := int64(len(body) - len(head)); added != e.length() {
		t.Errorf("the objects of %s have %d bytes, and take %d", list, e.length(), added)
	}
	return string(body), e
}

// TestEntities leaves the objects with a null out of a request, wherever in
// them that is, and puts a null in the answer for each of them. Where nothing
// is missing for an error, all are asked for, and the answer stays as it is.
func TestEntities(t *testing.T) {
	const head = `{"representations":[`
	for _, tc := range []struct{ name, objects, left, answer, want string }{
		{"no null", `{"id":1},{"l":[{"m":{}}]}`, `{"id":1},{"l":[{"m":{}}]}`, `{"_entities":[{"n":1},null]}`, `{"_entities":[{"n":1},null]}`},
		{"the first", `{"id":null},{"id":2}`, `{"id":2}`, `{"_entities":[{"n":2}]}`, `{"_entities":[null,{"n":2}]}`},
		{"the last", `{"id":1},{"id":2,"w":null}`, `{"id":1}`, ` { "_entities" : [ {"n":1} ] } `, `{"_entities":[{"n":1},null]}`},
		{"some between", `{"id":1},{"l":[{"m":null}]},null,{"id":4},{"id":5}`, `{"id":1},{"id":4},{"id":5}`, `{"_entities":[{"n":[1,{}]},null,{"n":5}],"other":[]}`, `{"_entities":[{"n":[1,{}]},null,null,null,{"n":5}]}`},
		{"a null in a string", `{"id":"null"},{"id":"\"null"}`, `{"id":"null"},{"id":"\"null"}`, `{"_entities":[{},{}]}`, `{"_entities":[{},{}]}`},
		{"the first list of two", `{"id":1}`, `{"id":1}`, `{"_entities":[{"n":1}],"_entities":[]}`, `{"_entities":[{"n":1}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, e := mustEntities(t, head, "["+tc.objects+"]", true)
			if body != head+tc.left {
				t.Errorf("the request is %s\nwant %s", body, head+tc.left)
			}
			got := sent{data: []byte(tc.answer), alone: true}
			if err := e.fit(&got); err != nil || string(got.data) != tc.want || got.alone {
				t.Errorf("fit(%s) = %s, %v, want %s", tc.answer, got.data, err, tc.want)
			}
		})
	}
	t.Run("all", func(t *testing.T) {
		const objects, answer = `{"id":null},{"id":2}`, `{"_entities":[null,{"n":2}],"other":[]}`
		body, e := mustEntities(t, head, "["+objects+"]", false)
		if body != head+objects {
			t.Errorf("the request is %s\nwant %s", body, head+objects)
		}
		got := sent{data: []byte(answer), alone: true}
		if err := e.fit(&got); err != nil || string(got.data) != answer || !got.alone {
			t.Errorf("fit(%s) = %s, %v, want it as it is", answer, got.data, err)
		}
	})
	t.Run("none", func(t *testing.T) {
		body, e := mustEntities(t, head, `[{"id":null},null]`, true, `{"id":null}`, `null`, `{"id":null}`)
		if got := e.none(); body != head || len(e.places) != 0 || string(got.data) != `{"_entities":[null,null]}` || got.lost != 3 {
			t.Errorf("the request is %s, and its answer %s for %d objects without a value, want %s for 3", body, got.data, got.lost, `{"_entities":[null,null]}`)
		}
	})
}

// TestPlaces counts what the engine takes for an entity as often as there are
// objects of the result that it is for, and those that have no value.
func TestPlaces(t *testing.T) {
	const a, b, c, d = `{"id":"a"}`, `{"id":"b"}`, `{"id":"c"}`, `{"id":null}`
	list := "[" + a + "," + b + "," + c + "," + d + "]"
	written := []string{a, b, a, d, a, c, d, b, a}
	takes := func(text string) int64 {
		var in sent
		var err error
		if in, err = resultIn([]byte(`{"data":` + text + `}`)); err != nil {
			t.Fatal(err)
		}
		return in.takes
	}
	const entity = `{"n":"long","m":[1,true]}`
	// The object with the list, an entity, a null and an object of nothing.
	const list0, null, none = 2*valueBytes + memberBytes, wordBytes + int64(len("null")), valueBytes + int64(len("{}"))
	one := takes(entity)
	if want := int64(4*valueBytes + 2*memberBytes + wordBytes + len(entity)); one != want {
		t.Errorf("the engine takes %d bytes for %s, want %d", one, entity, want)
	}
	for _, tc := range []struct {
		name        string
		without     bool
		answer      string
		places      []int64
		takes, lost int64
		data        string
	}{
		{"all", false, `{"_entities":[` + entity + `,null,{},` + entity + `]}`, []int64{4, 2, 1, 2}, list0 + 6*one + 2*null + none, 2, `{"_entities":[` + entity + `,null,{},` + entity + `]}`},
		{"without one", true, `{"_entities":[` + entity + `,null,{}]}`, []int64{4, 2, 1}, list0 + 4*one + 2*null + none, 4, `{"_entities":[` + entity + `,null,{},null]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, e := mustEntities(t, "", list, tc.without, written...)
			if !slices.Equal(e.places, tc.places) || e.all != 9 {
				t.Errorf("the objects stand for %v of %d, want %v of 9", e.places, e.all, tc.places)
			}
			got := sent{data: []byte(tc.answer)}
			if err := e.fit(&got); err != nil || got.takes != tc.takes || got.lost != tc.lost || string(got.data) != tc.data {
				t.Errorf("fit(%s) = %s, %v, with %d bytes and %d objects without a value, want %s with %d and %d", tc.answer, got.data, err, got.takes, got.lost, tc.data, tc.takes, tc.lost)
			}
		})
	}
	t.Run("a text that comes twice", func(t *testing.T) {
		_, e := mustEntities(t, "", "["+a+","+b+","+a+"]", false, a, b, a, b, a)
		if want := []int64{3, 2, 1}; !slices.Equal(e.places, want) {
			t.Errorf("the objects stand for %v, want %v", e.places, want)
		}
	})
	t.Run("more than can be counted", func(t *testing.T) {
		e := &entities{places: []int64{math.MaxInt64 / 100, 1}, all: math.MaxInt64}
		got := sent{data: []byte(`{"_entities":[` + entity + `,` + entity + `],"other":[1]}`)}
		if err := e.fit(&got); err != nil || got.takes != math.MaxInt64 {
			t.Errorf("the engine takes %d, %v, want the most that there can be", got.takes, err)
		}
	})
}

// TestNoEntities refuses answers that have others than the objects of the
// request, or none at all, and lists of another form.
func TestNoEntities(t *testing.T) {
	for _, tc := range []struct {
		name    string
		without bool
		want    string
	}{{"all", false, "3"}, {"without one", true, "2"}} {
		for answer, why := range map[string]string{
			`{"_entities":[{}]}`:          "it has 1 entities for the " + tc.want + " of the request",
			`{"_entities":[{},{},{},{}]}`: "it has 4 entities for the " + tc.want + " of the request",
			`{"_entities":null}`:          errNoEntities.Error(),
			`{"_entities":{"0":{}}}`:      errNoEntities.Error(),
			`{"entities":[{},{},{}]}`:     errNoEntities.Error(),
			`{}`:                          errNoEntities.Error(),
		} {
			_, e := mustEntities(t, "", `[{"id":1},{"id":null},{"id":3}]`, tc.without)
			if err := e.fit(&sent{data: []byte(answer)}); err == nil || err.Error() != why {
				t.Errorf("fit(%s) for %s = %v, want %s", answer, tc.name, err, why)
			}
		}
	}
	// The tally has two texts, the second of which is a null.
	for _, list := range []string{``, `{}`, `0`, `[0`, `[0,`, `[{]`, `[0,{}]`, `[{"id":1}]`, `["0"]`, `[true]`, `[-1]`, `[2]`, `[0.5]`} {
		count := newTally(memory())
		for _, text := range []string{`{"id":1}`, `null`} {
			count.one.Clear()
			if _, err := count.Write([]byte(text)); err != nil {
				t.Fatal(err)
			}
			if _, err := count.add(); err != nil {
				t.Fatal(err)
			}
		}
		if e, err := entitiesOf([]byte(list), false, count); !errors.Is(err, errInput) || e != nil {
			t.Errorf("entitiesOf(%s) = %v, %v, want %v", list, e, err, errInput)
		}
	}
}

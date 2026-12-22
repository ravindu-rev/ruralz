// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/kube"
)

// limits bound the objects of a set and the text they hold.
type limits struct {
	objects int
	bytes   int64
}

// set is the objects of one source as the followers of its kinds know
// them. It keeps objects while it holds no more than its limits allow, so
// at most one object past either limit, enough for the pipeline to refuse
// the Bundle (RZ-CFG-001). It is safe for concurrent use.
type set struct {
	clk   clock.Clock
	kinds []kind
	max   limits
	// work is signaled when a set may be due, or a kind failed or
	// recovered; look when an object's conditions are not what was written
	// last.
	work, look chan struct{}

	mu      sync.Mutex
	state   []kindState
	objects int
	bytes   int64
	// dirty reports a change since the set was last taken, the first at
	// first and the last at last.
	dirty       bool
	first, last time.Time
	// down is when the first of the kinds that fail now began to, and turned
	// when the last of them did, or another recovered.
	down, turned time.Time
	// authors are the field managers that changed an object since the set was
	// last taken; before the first time nobody is known to have.
	authors map[string]bool
	// takes counts the sets taken, and refs are the references of the last
	// maxRefs of them, oldest first.
	takes int
	refs  []string
}

// maxRefs is how many references of taken sets are remembered.
const maxRefs = 100

// kindState is what the follower of one kind knows.
type kindState struct {
	entries map[string]*entry
	// listed is set once the kind was listed.
	listed bool
	// left reports objects left out at the limits.
	left bool
	// failure is why the last list or watch failed, "" while the API server
	// answers.
	failure string
}

func newSet(clk clock.Clock, kinds []kind, most limits) *set {
	s := &set{
		clk: clk, kinds: kinds, max: most, state: make([]kindState, len(kinds)), authors: map[string]bool{},
		work: make(chan struct{}, 1), look: make(chan struct{}, 1),
	}
	for i := range s.state {
		s.state[i].entries = map[string]*entry{}
	}
	return s
}

// signal wakes the receiver of ch, now or when it next listens.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// restart expects a list of every kind from followers that start again.
// What is known, objects and failures, stays until it comes.
func (s *set) restart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state {
		s.state[i].listed = false
	}
}

// observer passes what a follower of the k-th kind learns to the set.
type observer struct {
	s *set
	k int
}

// Listed implements kube.ObjectObserver. An object at the version known
// keeps its entry; any other is translated alone, its spec let go after.
func (o observer) Listed(objects []kube.Object, more bool) {
	entries := make([]*entry, len(objects))
	for i := range objects {
		if entries[i] = o.s.at(o.k, objects[i].Name, objects[i].Version); entries[i] == nil {
			entries[i] = newEntry(o.s.kinds[o.k].name, objects[i])
		}
		objects[i] = kube.Object{}
	}
	o.s.replace(o.k, entries, more)
}

// Changed implements kube.ObjectObserver.
func (o observer) Changed(obj kube.Object) { o.s.change(o.k, newEntry(o.s.kinds[o.k].name, obj)) }

// Deleted implements kube.ObjectObserver.
func (o observer) Deleted(name string) { o.s.remove(o.k, name) }

// Current implements kube.ObjectObserver.
func (o observer) Current() {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	o.s.answeredLocked(o.k)
}

// Failed implements kube.ObjectObserver.
func (o observer) Failed(err error) {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if o.s.state[o.k].failure == "" {
		o.s.turned = o.s.clk.Now()
	}
	o.s.state[o.k].failure = err.Error()
	if o.s.down.IsZero() {
		o.s.down = o.s.turned
	}
	signal(o.s.work)
}

// at returns the entry of the k-th kind named name when it is at version.
func (s *set) at(k int, name, version string) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.state[k].entries[name]; e != nil && e.obj.Version == version {
		return e
	}
	return nil
}

// replace makes entries all the objects of the k-th kind.
func (s *set) replace(k int, entries []*entry, more bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &s.state[k]
	old := st.entries
	for _, e := range old {
		s.objects--
		s.bytes -= int64(len(e.text))
	}
	same := 0
	st.entries, st.left = make(map[string]*entry, len(entries)), more
	for _, e := range entries {
		if s.sinceLocked(e, old[e.id.Name]) {
			same++
		}
		s.addLocked(k, e)
	}
	if !st.listed || same != len(entries) || same != len(old) {
		s.touchLocked()
	}
	st.listed = true
	s.answeredLocked(k)
	signal(s.look)
}

// change makes e the k-th kind's object of its name.
func (s *set) change(k int, e *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	was := s.dropLocked(k, e.id.Name)
	if !s.sinceLocked(e, was) {
		s.touchLocked()
	}
	s.addLocked(k, e)
	if was == nil || !slices.Equal(was.obj.Conditions, e.obj.Conditions) {
		signal(s.look)
	}
	s.answeredLocked(k)
}

// remove forgets the k-th kind's object named name.
func (s *set) remove(k int, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dropLocked(k, name) != nil {
		s.touchLocked()
	}
	s.answeredLocked(k)
}

// wrote takes over the API server's answer to a write of e's status,
// unless a watch event told of a later state first.
func (s *set) wrote(k int, e *entry, answer kube.Object) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state[k].entries[e.id.Name] == e {
		s.state[k].entries[e.id.Name] = e.with(answer)
	}
}

// sinceLocked notes since when the set holds what e says and who made it
// say so, and reports whether was, the entry e replaces, said the same.
func (s *set) sinceLocked(e, was *entry) bool {
	switch {
	case was == e:
		return true
	case was != nil && was.sum == e.sum:
		// An entry some snapshot holds already is at was.after: only a fresh
		// one is written to.
		if e.after != was.after {
			e.after = was.after
		}
		return true
	default:
		e.after = s.takes
		for _, c := range e.obj.Changes {
			old := was != nil && slices.ContainsFunc(was.obj.Changes, func(o kube.Change) bool { return o.Manager == c.Manager && o.Time.Equal(c.Time) })
			if s.takes > 0 && !old {
				s.authors[c.Manager] = true
			}
		}
		return false
	}
}

// addLocked keeps e unless the set is past a limit already.
func (s *set) addLocked(k int, e *entry) {
	if s.pastLocked() {
		s.state[k].left = true
		return
	}
	s.state[k].entries[e.id.Name] = e
	s.objects++
	s.bytes += int64(len(e.text))
}

// dropLocked forgets an object and returns it, nil when it is not kept.
func (s *set) dropLocked(k int, name string) *entry {
	e := s.state[k].entries[name]
	if e != nil {
		delete(s.state[k].entries, name)
		s.objects--
		s.bytes -= int64(len(e.text))
	}
	return e
}

// pastLocked reports a set past a limit.
func (s *set) pastLocked() bool { return s.objects > s.max.objects || s.bytes > s.max.bytes }

// leftLocked reports objects left out.
func (s *set) leftLocked() bool {
	return slices.ContainsFunc(s.state, func(st kindState) bool { return st.left })
}

// touchLocked records a change of what the set holds.
func (s *set) touchLocked() {
	now := s.clk.Now()
	if !s.dirty {
		s.dirty, s.first = true, now
	}
	s.last = now
	signal(s.work)
}

// answeredLocked records that the API server answers for the k-th kind.
// Once it does for every kind again, a change that was seen before waits
// its window anew: others may have been missed meanwhile.
func (s *set) answeredLocked(k int) {
	if s.state[k].failure == "" {
		return
	}
	s.state[k].failure = ""
	s.turned = s.clk.Now()
	signal(s.work)
	if slices.ContainsFunc(s.state, func(st kindState) bool { return st.failure != "" }) {
		return
	}
	s.down = time.Time{}
	if s.dirty {
		s.first, s.last = s.turned, s.turned
	}
}

// due returns when the set is to be taken, once it was quiet for Window
// but at most MaxDelay after its first change; false while it did not
// change or some kind is not known as it is.
func (s *set) due() (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty || slices.ContainsFunc(s.state, func(st kindState) bool { return !st.listed || st.failure != "" }) {
		return time.Time{}, false
	}
	quiet, latest := s.last.Add(Window), s.first.Add(MaxDelay)
	if quiet.Before(latest) {
		return quiet, true
	}
	return latest, true
}

// shrunk reports that the set left objects out and holds fewer than its
// limits since: only listing again tells whether the namespace fits.
func (s *set) shrunk() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leftLocked() && !s.pastLocked()
}

// outage returns the kinds that fail now and each distinct reason, since
// when the first does, and when the kinds last changed.
func (s *set) outage() (kinds, reasons []string, down, turned time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, st := range s.state {
		if st.failure == "" {
			continue
		}
		kinds = append(kinds, string(s.kinds[i].name))
		if !slices.Contains(reasons, st.failure) {
			reasons = append(reasons, st.failure)
		}
	}
	return kinds, reasons, s.down, s.turned
}

// live returns the objects known now by kind, then name, each with the
// index of its kind.
func (s *set) live() []liveEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveLocked()
}

func (s *set) liveLocked() []liveEntry {
	out := make([]liveEntry, 0, s.objects)
	for k := range s.state {
		for _, e := range s.state[k].entries {
			out = append(out, liveEntry{entry: e, kind: k})
		}
	}
	slices.SortFunc(out, func(a, b liveEntry) int { return compareIDs(a.id, b.id) })
	return out
}

// liveEntry is an object of a set with the index of its kind.
type liveEntry struct {
	*entry
	kind int
}

func compareIDs(a, b diag.ResourceID) int {
	return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.Name, b.Name))
}

// snapshot is a set at the moment it was taken. It is immutable.
type snapshot struct {
	// entries are the objects by kind, then name, and byID the same.
	entries []*entry
	byID    map[diag.ResourceID]*entry
	// over reports a set past its limits, whose Bundle cannot be built.
	over bool
	// ref is the set's reference: the digest promotion compares in place of
	// a commit.
	ref string
	// authors are the field managers seen to change an object since the set
	// before this one.
	authors map[string]bool
	// number counts the sets taken up to this one, and refs are the
	// references of the last ones, this one's at the end.
	number int
	refs   []string
}

// take returns the set and waits for the next change.
func (s *set) take() *snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirty = false
	live := s.liveLocked()
	sn := &snapshot{entries: make([]*entry, len(live)), byID: make(map[diag.ResourceID]*entry, len(live)), over: s.pastLocked() || s.leftLocked()}
	for i, e := range live {
		sn.entries[i], sn.byID[e.id] = e.entry, e.entry
	}
	sn.ref = reference(sn.entries, sn.over)
	sn.authors, s.authors = s.authors, map[string]bool{}
	s.takes++
	s.refs = append(s.refs, sn.ref)
	s.refs = s.refs[max(0, len(s.refs)-maxRefs):]
	sn.number, sn.refs = s.takes, slices.Clone(s.refs)
	return sn
}

// taken returns the number of the last set taken whose reference is ref,
// zero for one this leader did not take, or too many sets ago.
func (sn *snapshot) taken(ref string) int {
	for i, r := range slices.Backward(sn.refs) {
		if r == ref {
			return sn.number - (len(sn.refs) - 1 - i)
		}
	}
	return 0
}

// reference returns the digest of a set: the SHA-256 of one line per
// object, its kind, name and sum, in order. It names no namespace, so equal
// sets of two namespaces are one change to promotion.from. Which objects a
// set past its limits keeps depends on the order they arrive in, so all of
// those have one reference.
func reference(entries []*entry, over bool) string {
	h := sha256.New()
	if over {
		_, _ = h.Write([]byte("past the limits\n"))
	} else {
		for _, e := range entries {
			_, _ = fmt.Fprintf(h, "%s/%s %x\n", e.id.Kind, e.id.Name, e.sum)
		}
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// source returns the change that sn is after prev, the zero Source for a
// namespace's first set. Its time is the API server's of the newest change
// in the set and never goes back, as a deletion leaves no time behind. Its
// authors are the field managers that changed an object since prev, seen by
// this leader or by the API server's times, each by the name it gave
// itself, so none is verified; a deletion names nobody.
func (sn *snapshot) source(namespace string, prev fleet.Source) fleet.Source {
	out := fleet.Source{Kind: fleet.SourceCRD, Name: namespace, Ref: sn.ref, Time: prev.Time}
	names := maps.Clone(sn.authors)
	for _, e := range sn.entries {
		if t := e.changed(); t.After(out.Time) {
			out.Time = t.UTC()
		}
		for _, c := range e.obj.Changes {
			// Times are whole seconds: a change in the second of prev is new
			// when prev does not name its author.
			known := c.Time.Before(prev.Time) || c.Time.Equal(prev.Time) &&
				slices.ContainsFunc(prev.Authors, func(a fleet.Author) bool { return a.Name == c.Manager })
			if !known {
				names[c.Manager] = true
			}
		}
	}
	delete(names, "")
	sorted := slices.Sorted(maps.Keys(names))
	for _, name := range sorted[:min(len(sorted), MaxAuthors)] {
		out.Authors = append(out.Authors, fleet.Author{Name: name})
	}
	return out
}

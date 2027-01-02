// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/logsink"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// maxPartitions is how many partitions of one source a view has (target).
const maxPartitions = 1000

// face is what a Revision says of a source that a view shows.
type face struct {
	upstream, group string
	protocol        v1alpha1.UpstreamProtocol
}

func faceOf(src *snapshot.EventSource) face {
	return face{upstream: src.Upstream, group: src.Group, protocol: src.Protocol}
}

// shown is what a look at a source has left for those that ask from outside. Nobody
// changes it.
type shown struct {
	face face
	// cur is the consumer that counts, nil while there is none, and lag the handle for
	// what waits at its broker. all are those that the source has: cur first, then the one
	// that is to take its place and those on their way out.
	cur *consumer
	lag emit.OptionalGauge
	all []*consumer
	// reads, since and why are those of the source.
	reads bool
	since time.Time
	why   error
}

// show has the others see the source as it is.
func (s *source) show() {
	v := &shown{face: s.face, cur: s.cur, lag: s.metrics.Load().Lag, reads: s.reads, since: s.since, why: s.why}
	for _, c := range append([]*consumer{s.cur, s.next}, s.leaving...) {
		if c != nil {
			v.all = append(v.all, c)
		}
	}
	s.shown.Store(v)
}

// halt is why a source stands still at a message.
type halt struct {
	// cause is one of adminapi.StoppedPoison and those beside it, and since is when that
	// began.
	cause string
	since time.Time
	// end is how the last attempt of the message went, and letter how its dead letter was
	// refused, nil without one.
	end    messageKind
	letter *ingress.LetterEnding
	// topic, position and attempts are those of the message.
	topic, position string
	attempts        int
}

// notes are what the messages of a source leave for a view of it. Its methods are safe for
// concurrent use.
type notes struct {
	// atWork counts the messages that Work has.
	atWork atomic.Int64

	mu sync.Mutex
	// waits has the code of what each message waits for that is held, and halts why the
	// source stands still at each one that it does at.
	waits map[*message]string
	halts map[*message]halt
}

// hold notes that m waits for what code says, until release.
func (n *notes) hold(m *message, code string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.waits == nil {
		n.waits = map[*message]string{}
	}
	n.waits[m] = code
}

func (n *notes) release(m *message) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.waits, m)
}

// stop notes that the source stands still at m for h, until goOn.
func (n *notes) stop(m *message, h halt) {
	h.topic, h.position, h.attempts = m.d.Topic, m.d.Position, m.tried
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.halts == nil {
		n.halts = map[*message]halt{}
	}
	n.halts[m] = h
}

func (n *notes) goOn(m *message) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.halts, m)
}

// read returns how many messages wait for each code, and where the source stands still, the
// oldest first.
func (n *notes) read() (waits map[string]int, halts []halt) {
	n.mu.Lock()
	waits = make(map[string]int, len(n.waits))
	for _, code := range n.waits {
		waits[code]++
	}
	halts = slices.Collect(maps.Values(n.halts))
	n.mu.Unlock()
	slices.SortFunc(halts, func(a, b halt) int { return cmp.Or(a.since.Compare(b.since), cmp.Compare(a.position, b.position)) })
	return waits, halts
}

// View returns the body of /debug/event-sources (docs/architecture/03-data-plane.md "Admin
// endpoints"). It has what the sources know of themselves, and asks no broker.
func (e *Engine) View() adminapi.EventSources {
	revision, sources, draining := e.present()
	names := slices.AppendSeq(slices.Collect(maps.Keys(revision)), maps.Keys(sources))
	slices.Sort(names)
	names = slices.Compact(names)
	out := adminapi.EventSources{EventSources: make([]adminapi.EventSourceInfo, 0, len(names))}
	for _, name := range names {
		v, s := &shown{}, sources[name]
		if s != nil {
			v = s.shown.Load()
		}
		is, in := v.face, revision[name]
		if in != nil {
			is = faceOf(in)
		}
		info := adminapi.EventSourceInfo{
			Name: name, Upstream: is.upstream, Protocol: string(is.protocol), Group: is.group,
			Reading: v.reads, Since: stamp(v.since), Ending: in == nil || draining, Held: []adminapi.HeldInfo{},
		}
		info.ErrorKind, info.Reason = wordsOf(v.why)
		var (
			parts []ingress.Partition
			halts []halt
		)
		if s != nil {
			parts, halts = s.tell(v, &info)
		}
		if is.protocol == v1alpha1.UpstreamProtocolKafka {
			info.Partitions, info.PartitionsOmitted = partitionsOf(parts, halts)
		} else {
			info.Partitions = []adminapi.PartitionInfo{wholeOf(halts)}
		}
		out.EventSources = append(out.EventSources, info)
	}
	return out
}

// present returns the event sources of the active Revision, those that the Engine has, and
// whether it drains.
func (e *Engine) present() (revision map[string]*snapshot.EventSource, sources map[string]*source, draining bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if snap := e.c.Snapshots.Active(); snap != nil {
		revision = snap.EventSources
	}
	return revision, maps.Clone(e.sources), e.draining
}

// tell adds to info what s, of which v was seen, and its messages say, and returns the
// partitions that it has and where it stands still.
func (s *source) tell(v *shown, info *adminapi.EventSourceInfo) (parts []ingress.Partition, halts []halt) {
	if n, known := s.lagOf(v.cur); known {
		info.Lag = &n
	}
	waits, halts := s.notes.read()
	info.AtWork = s.notes.atWork.Load()
	for _, code := range slices.Sorted(maps.Keys(waits)) {
		info.Held = append(info.Held, adminapi.HeldInfo{Code: text(code), Messages: waits[code]})
	}
	for i := range halts {
		if halts[i].cause != adminapi.StoppedFault {
			info.Paused++
		}
	}
	// While one consumer takes the place of another one, both may have a partition for a
	// moment: the one that counts goes first.
	seen := map[spot]bool{}
	for _, c := range v.all {
		for _, p := range s.partitionsOf(c) {
			if at := (spot{p.Topic, p.Number}); !seen[at] {
				seen[at] = true
				parts = append(parts, p)
			}
		}
	}
	return parts, halts
}

// partitionsOf returns the partitions that c has, a consumer of s.
func (s *source) partitionsOf(c *consumer) []ingress.Partition {
	defer goroutine.Catch(s.log.fault)
	return c.client.Partitions()
}

// spot is a partition of Kafka.
type spot struct {
	topic  string
	number int32
}

// spotOf returns the partition of h, whose position is <topic>/<partition>/<offset>.
func spotOf(h *halt) (at spot, ok bool) {
	number, _, _ := strings.Cut(strings.TrimPrefix(h.position, h.topic+"/"), "/")
	n, err := strconv.ParseInt(number, 10, 32)
	return spot{h.topic, int32(n)}, err == nil
}

// partition is a partition of Kafka with why it stands still, if it does: at a message, or
// since the consumer cannot read on.
type partition struct {
	ingress.Partition
	halt *halt
}

func (p *partition) stands() bool { return p.halt != nil || p.Stopped != nil }

// partitionsOf returns what a view has of the partitions parts of a source that stands still
// at halts: those that stand still first, and no more than maxPartitions, with the number of
// those that it leaves out. A message may outlive the partition that it is from, whose
// consumer knows nothing of it any more.
func partitionsOf(parts []ingress.Partition, halts []halt) (list []adminapi.PartitionInfo, omitted int) {
	all := make([]partition, 0, len(parts))
	at := make(map[spot]int, len(parts))
	for _, p := range parts {
		at[spot{p.Topic, p.Number}] = len(all)
		all = append(all, partition{Partition: p})
	}
	for i := range halts {
		h := &halts[i]
		where, ok := spotOf(h)
		if !ok {
			continue
		}
		n, ok := at[where]
		if !ok {
			n = len(all)
			at[where] = n
			all = append(all, partition{Partition: ingress.Partition{Topic: where.topic, Number: where.number, Next: -1, End: -1}})
		}
		if all[n].halt == nil {
			all[n].halt = h
		}
	}
	slices.SortFunc(all, func(a, b partition) int {
		if a.stands() != b.stands() {
			if a.stands() {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.Topic, b.Topic), cmp.Compare(a.Number, b.Number))
	})
	if omitted = len(all) - maxPartitions; omitted > 0 {
		all = all[:maxPartitions]
	}
	list = make([]adminapi.PartitionInfo, 0, len(all))
	for i := range all {
		p := &all[i]
		info := adminapi.PartitionInfo{Topic: &p.Topic, Partition: &p.Number, NextOffset: offset(p.Next), EndOffset: offset(p.End)}
		switch {
		case p.halt != nil:
			info.Stopped = p.halt.info()
		case p.Stopped != nil:
			info.Stopped = &adminapi.StoppedInfo{Since: stamp(p.Since), Cause: adminapi.StoppedUnreadable}
			info.Stopped.ErrorKind, info.Stopped.Reason = wordsOf(p.Stopped)
			if p.Offset >= 0 {
				info.Stopped.Position = text(p.Topic + "/" + strconv.Itoa(int(p.Number)) + "/" + strconv.FormatInt(p.Offset, 10))
			}
		}
		list = append(list, info)
	}
	return list, max(omitted, 0)
}

// wholeOf returns the one entry of a source that has no partitions, and that stands still at
// halts, the oldest first.
func wholeOf(halts []halt) (info adminapi.PartitionInfo) {
	if len(halts) > 0 {
		info.Topic, info.Stopped = text(logsink.Words(halts[0].topic)), halts[0].info()
	}
	return info
}

// info returns what a view has of h.
func (h *halt) info() *adminapi.StoppedInfo {
	i := &adminapi.StoppedInfo{Since: stamp(h.since), Cause: h.cause, Code: text(h.end.code), Attempts: h.attempts}
	if h.position != "" {
		i.Position = text(placeOf(h.position))
	}
	if h.end.status != 0 {
		i.Status = &h.end.status
	}
	if h.letter != nil {
		i.ErrorKind, i.Reason = wordsOfLetter(h.letter)
	}
	return i
}

// wordsOf returns the error kind of err, where a client of a broker has found one, and what
// err is in words that never vary, both nil without an error. So they hold nothing that a
// broker said, and nothing of a message, a setting or a secret, which is for the log alone.
func wordsOf(err error) (kind, reason *string) {
	var (
		known *messaging.Error
		unfit *unfit
	)
	switch {
	case errors.As(err, &known):
		return text(known.Kind.String()), text(known.Reason.String())
	case errors.As(err, &unfit):
		return nil, text(unfit.says)
	case errors.Is(err, errNoRoom), errors.Is(err, errFault), errors.Is(err, errClosing):
		return nil, text(err.Error())
	}
	return nil, nil
}

// wordsOfLetter is wordsOf for a dead letter that was refused as end says.
func wordsOfLetter(end *ingress.LetterEnding) (kind, reason *string) {
	if end.Kind != resilience.KindNone {
		kind = text(end.Kind.String())
	}
	if end.Detail != "" {
		return kind, text(end.Detail)
	}
	switch code, _ := errcode.CodeOf(end.Err); code {
	case "RZ-RT-003":
		return kind, text("the dead letter is larger than messaging.maxValueBytes of its Upstream")
	case codeFault:
		return kind, text(errFault.Error())
	}
	return kind, text("the dead letter cannot be published")
}

// stamp formats t in RFC 3339 UTC; nil for the zero time.
func stamp(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	return text(t.UTC().Format(time.RFC3339Nano))
}

// text returns s; nil when it is empty.
func text(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// offset returns n; nil where nobody knows it.
func offset(n int64) *int64 {
	if n < 0 {
		return nil
	}
	return &n
}

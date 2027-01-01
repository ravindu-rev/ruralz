// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/logsink"
)

// The messages of the process log about event sources.
const (
	msgTakes = "event source takes messages"
	msgStops = "event source takes no messages"
	// These are of the consumer that is to take the place of another one, after a
	// Revision or a secret gave the source another way to its brokers.
	msgRenewed = "event source takes messages with its new settings"
	msgBeside  = "event source has no connection with its new settings: the one with the old settings stays"
	// These are of one message, by its fate.
	msgNoRoom        = "event source holds a message: limits.maxBufferedBytes has no room for it"
	msgPaused        = "event source paused at a message that cannot succeed"
	msgGoesOn        = "event source goes on after the message that it was paused at"
	msgSkipped       = "event source skipped a message that cannot succeed"
	msgDropped       = "event source read past a message that is too large: nobody gets it"
	msgLetterHeld    = "event source holds a message: its dead letter is not published yet"
	msgLetterRefused = "event source paused at a message: its dead letter cannot be published"
	msgFault         = "event source panic recovered"
)

// fate is what becomes of a message, as far as the log tells it.
type fate uint8

const (
	// heldForRoom is a message that the buffer budget has no room for.
	heldForRoom fate = iota + 1
	paused
	goesOn
	skipped
	// dropped is one that the consumer did not take.
	dropped
	// letterHeld and letterRefused are of its dead letter.
	letterHeld
	letterRefused
)

// lines are what one source has to say in the process log, in a bounded number: the first
// thing of a kind at once, and what follows within a minute in one line with its count
// (logsink.Repeats). Its methods are safe for concurrent use but for takes, stops and
// beside, which the goroutine of the source calls.
type lines struct {
	log *slog.Logger

	states   *logsink.Repeats[stateKind, error]
	messages *logsink.Repeats[messageKind, messageFacts]
	// faults are by the type of what the Node panicked with.
	faults *logsink.Repeats[string, goroutine.Fault]
	// why and aside are what stops and beside said last.
	why, aside stateKind

	mu sync.Mutex
	// taking is whether the source takes messages, and told whether the last line about
	// that says so.
	taking, told bool
}

// stateKind is a cause for which a source takes no messages, or with beside its second
// consumer, and with renewed the change from one consumer to the other.
type stateKind struct {
	beside, renewed bool
	// kind and reason are those that the client of a broker has found.
	kind   resilience.Kind
	reason messaging.Reason
	// text is the cause of a consumer that did not start.
	text string
}

// messageKind is what becomes of messages after one kind of ending.
type messageKind struct {
	fate   fate
	code   string
	status int
}

// messageFacts are what a line says of the last of those messages.
type messageFacts struct {
	topic, position string
	attempts        int
	// size is that of a message that was dropped.
	size int64
	// upstream and err are of its dead letter.
	upstream string
	err      error
}

// newLines returns the lines of the source called name. failed hears of a fault of a line
// that is logged at the end of its minute.
func newLines(clk clock.Clock, log *slog.Logger, name string, failed func(goroutine.Fault)) *lines {
	l := &lines{log: log.With(slog.String(catalog.KeyEventSource, name))}
	l.states = logsink.NewRepeats(clk, l.sayState, failed)
	l.messages = logsink.NewRepeats(clk, l.sayMessage, failed)
	l.faults = logsink.NewRepeats(clk, l.sayFault, failed)
	return l
}

// takes says that the source takes messages, unless the last line says so already.
func (l *lines) takes() {
	l.why = stateKind{}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.taking = true
	l.sayTakesLocked()
}

func (l *lines) sayTakesLocked() {
	if l.taking && !l.told {
		l.told = true
		l.log.Info(msgTakes)
	}
}

// stops says why the source takes no messages, each cause once.
func (l *lines) stops(why error) {
	l.mu.Lock()
	l.taking = false
	l.mu.Unlock()
	if k := kindOf(why, false); k != l.why {
		l.why = k
		l.states.Add(k, why)
	}
}

// beside says why the second consumer of a source takes no messages, each cause once. Nil
// is none.
func (l *lines) beside(why error) {
	if why == nil {
		l.aside = stateKind{}
		return
	}
	if k := kindOf(why, true); k != l.aside {
		l.aside = k
		l.states.Add(k, why)
	}
}

// renewed says that the second consumer has taken the place of the first.
func (l *lines) renewed() { l.states.Add(stateKind{renewed: true}, nil) }

// kindOf returns the kind of a cause.
func kindOf(why error, beside bool) stateKind {
	var known *messaging.Error
	if errors.As(why, &known) {
		return stateKind{beside: beside, kind: known.Kind, reason: known.Reason}
	}
	return stateKind{beside: beside, text: logsink.Words(why.Error())}
}

// sayState logs a cause. A line that only tells how often there was one may come when the
// source takes messages again, and then another line says that.
func (l *lines) sayState(k stateKind, why error, n int) {
	if k.renewed {
		l.log.Info(msgRenewed, slog.Int(catalog.KeyCount, n))
		return
	}
	attrs := append(attrsOf(why), slog.Int(catalog.KeyCount, n))
	if k.beside {
		l.log.Warn(msgBeside, attrs...)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.told = false
	l.log.Warn(msgStops, attrs...)
	l.sayTakesLocked()
}

// attrsOf returns the attributes of a line about err, which may hold words of a broker.
func attrsOf(err error) []any {
	var (
		known *messaging.Error
		unfit *unfit
	)
	switch {
	case errors.As(err, &known):
		return known.LogAttrs()
	case errors.As(err, &unfit):
		return []any{slog.String(catalog.KeyReason, unfit.says), slog.String(catalog.KeyError, logsink.Words(err.Error()))}
	}
	return []any{slog.String(catalog.KeyError, logsink.Words(err.Error()))}
}

// placeOf returns the position of a message as a line or a view may have it: what the
// broker calls the topic or the stream as logsink.Words has the words of another party, and
// the numbers behind that whole.
func placeOf(position string) string {
	name, numbers, _ := strings.Cut(position, "/")
	return logsink.Words(name) + "/" + numbers
}

// message says what becomes of m, whose last attempt went as end says. letter is how its
// dead letter went, and nil without one.
func (l *lines) message(f fate, m *message, end *ingress.Ending, letter *ingress.LetterEnding) {
	facts := messageFacts{topic: m.d.Topic, position: m.d.Position, attempts: m.tried}
	if letter != nil {
		facts.upstream, facts.err = letter.Upstream, letter.Err
	}
	l.messages.Add(messageKindOf(f, end), facts)
}

// dropped says that the consumer read past a message of size bytes.
func (l *lines) dropped(topic string, size int64) {
	l.messages.Add(messageKind{fate: dropped}, messageFacts{topic: topic, size: size})
}

func messageKindOf(f fate, end *ingress.Ending) messageKind {
	return messageKind{fate: f, code: end.Code, status: end.Status}
}

func (l *lines) sayMessage(k messageKind, f messageFacts, n int) {
	attrs := []any{slog.String(catalog.KeyTopic, logsink.Words(f.topic))}
	if f.position != "" {
		attrs = append(attrs, slog.String(catalog.KeyPosition, placeOf(f.position)))
	}
	if k.code != "" {
		attrs = append(attrs, slog.String(catalog.KeyCode, k.code))
	}
	if k.status != 0 {
		attrs = append(attrs, slog.Int(catalog.KeyStatus, k.status))
	}
	if f.upstream != "" {
		attrs = append(attrs, slog.String(catalog.KeyUpstream, f.upstream))
	}
	if f.err != nil {
		attrs = append(attrs, attrsOf(f.err)...)
	}
	if k.fate == dropped {
		attrs = append(attrs, slog.Int64(catalog.KeyBytes, f.size))
	} else {
		attrs = append(attrs, slog.Int(catalog.KeyAttempts, f.attempts))
	}
	attrs = append(attrs, slog.Int(catalog.KeyCount, n))
	switch k.fate {
	case heldForRoom:
		l.log.Warn(msgNoRoom, attrs...)
	case paused:
		l.log.Warn(msgPaused, attrs...)
	case goesOn:
		l.log.Info(msgGoesOn, attrs...)
	case skipped:
		l.log.Warn(msgSkipped, attrs...)
	case dropped:
		l.log.Warn(msgDropped, attrs...)
	case letterHeld:
		l.log.Warn(msgLetterHeld, attrs...)
	case letterRefused:
		l.log.Warn(msgLetterRefused, attrs...)
	}
}

// fault says that f was recovered, with the stack that shows where. The value stays out of
// the log, since it may hold what a message does.
func (l *lines) fault(f goroutine.Fault) { l.faults.Add(f.Type(), f) }

func (l *lines) sayFault(_ string, last goroutine.Fault, n int) {
	l.log.Error(msgFault, append(faultlog.Attrs(last), catalog.KeyCount, n)...)
}

// end says what was only counted so far. Nothing may come after it.
func (l *lines) end() {
	l.states.Flush()
	l.messages.Flush()
	l.faults.Flush()
}

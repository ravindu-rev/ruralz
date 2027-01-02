// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/nats-io/nats.go"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
)

// feed is a connection over which a server gives messages to the Node, and
// answers to what it asks and confirms. Its methods belong to the goroutine of
// the session.
type feed struct {
	*line
	// in gets all that comes to the subscriptions, and news a value when the
	// session has to look at the feed again.
	in   chan *nats.Msg
	news chan struct{}
	// beat pings the server, and uncut ends what ends the connection with the
	// context of the session.
	beat  *wire.Beat
	uncut func() bool

	// answers is where the server answers, and pulls where it puts the messages
	// of the requests of this round. A request ends before its time only with the
	// subscription that its messages come to, so each round has one of its own.
	answers, pulls *nats.Subscription
	round          uint64
	// open is the request that is open at the server, and nil without one.
	open *request
	// leaving are the subscriptions of earlier rounds that have still to end, and
	// ending counts those whose last messages may be on their way.
	leaving []*nats.Subscription
	ending  atomic.Int64
	// pings counts the pings on this connection, those of the library included,
	// and pongs their answers.
	pings uint64
	pongs atomic.Uint64

	// forbidden is the first thing since the last look that the user of the Node
	// may not do; the lock of the line guards it.
	forbidden *messaging.Error
}

func newFeed(clk clock.Clock, in chan *nats.Msg, news chan struct{}) *feed {
	f := &feed{line: newLine(clk, newInbox()), in: in, news: news}
	f.deaf = f.wake
	f.denied = func(subject string, cause error) {
		f.mu.Lock()
		if f.forbidden == nil {
			f.forbidden = messaging.Refused(messaging.ReasonNotReadable, fmt.Errorf("the user may not publish to %s: %w", wire.Quote(subject), cause))
		}
		f.mu.Unlock()
		f.wake()
	}
	f.ponged = func() {
		f.pongs.Add(1)
		f.wake()
	}
	return f
}

// wake makes the session look at the feed.
func (f *feed) wake() {
	select {
	case f.news <- struct{}{}:
	default:
	}
}

// listen subscribes to the answers and to the messages of the first round.
func (f *feed) listen(ctx context.Context) error {
	var err error
	if f.answers, err = f.lib.ChanSubscribe(f.inbox+"*", f.in); err != nil {
		return f.refused(err)
	}
	if err := f.begin(); err != nil {
		return f.refused(err)
	}
	if err := f.allowed(ctx); err != nil {
		return err
	}
	f.pings = f.pongs.Load()
	return nil
}

// begin subscribes to the messages of the next round.
func (f *feed) begin() (err error) {
	f.round++
	f.pulls, err = f.lib.ChanSubscribe(f.reply("*"), f.in)
	return err
}

// reply is where the messages of a request of this round go.
func (f *feed) reply(request string) string {
	return f.inbox + strconv.FormatUint(f.round, 36) + "." + request
}

// answer is where the server answers what has token.
func (f *feed) answer(token string) string { return f.inbox + token }

// tokenOf returns what reply and answer ended the subject with.
func tokenOf(subject string) string { return subject[strings.LastIndexByte(subject, '.')+1:] }

// ask sends a request for messages to subject. It goes out through the library,
// after the subscription that its messages come to.
func (f *feed) ask(subject, request string, body []byte) {
	err := error(nil)
	if f.pulls == nil {
		err = f.begin()
	}
	if err == nil {
		err = f.lib.PublishRequest(subject, f.reply(request), body)
	}
	if err != nil {
		f.Cut(err)
	}
}

// part is for a request that the Node wants no more. Nobody can take one back: it ends
// with its last message, with its time, or once the Node does not listen. Then a message
// that is on its way from one server of the cluster to another one is lost there, and
// comes again only after the AckWait. So the Node waits for the end of the request, but
// for the long one of an idle source, for which hardly ever a message comes.
func (f *feed) part() {
	if f.open != nil && f.open.idle {
		f.drop()
	}
}

// drop ends the round, and so the request that is open. What the server has for it
// comes all the same, but not what another server of the cluster has just sent there.
func (f *feed) drop() {
	f.open = nil
	if f.pulls != nil {
		f.leaving = append(f.leaving, f.pulls)
		f.pulls = nil
	}
}

// ping sends the next ping when it is due.
func (f *feed) ping() {
	if f.beat.Next() {
		f.pings++
	}
}

// retire ends the subscriptions of earlier rounds. The library pings the server
// to learn that the last message has come, and takes the next PONG for the answer.
// So no ping of the Beat may be under way then: the library would throw the rest
// of the messages away, which would come again only after the AckWait.
func (f *feed) retire() {
	if len(f.leaving) == 0 || f.pongs.Load() < f.pings {
		return
	}
	for _, sub := range f.leaving {
		f.pings++
		f.ending.Add(1)
		sub.SetClosedHandler(func(string) {
			// The library holds its locks.
			f.ending.Add(-1)
			f.wake()
		})
		if err := sub.Drain(); err != nil {
			f.Cut(err)
		}
	}
	f.leaving = nil
	f.beat.Pinged()
}

// calm reports whether every message of the earlier rounds has come.
func (f *feed) calm() bool { return len(f.leaving) == 0 && f.ending.Load() == 0 }

// over reports whether no message comes any more.
func (f *feed) over() bool { return f.open == nil && f.calm() }

// trouble returns what the user of the Node may not do, once.
func (f *feed) trouble() *messaging.Error {
	f.mu.Lock()
	defer f.mu.Unlock()
	why := f.forbidden
	f.forbidden = nil
	return why
}

// atLeast reports whether the server has at least the version major.minor. One
// that says none that can be read counts as new.
func (f *feed) atLeast(major, minor int) bool {
	parts := strings.SplitN(f.lib.ConnectedServerVersion(), ".", 3)
	if len(parts) < 2 {
		return true
	}
	a, err1 := strconv.Atoi(parts[0])
	b, err2 := strconv.Atoi(parts[1])
	return err1 != nil || err2 != nil || a > major || a == major && b >= minor
}

// close ends the connection and waits until it holds nothing any more.
func (f *feed) close() {
	f.uncut()
	f.beat.Stop()
	f.line.close()
}

// connect returns a feed of the next server that takes the Node. It ends with
// ctx.
func (r *reader) connect(ctx context.Context, in chan *nats.Msg, news chan struct{}) (*feed, error) {
	var open *feed
	err := r.ring.Round(ctx, func(ctx context.Context, address string) error {
		open = newFeed(r.s.Clock, in, news)
		return r.dialer.open(ctx, address, open.line, open.listen)
	})
	if err != nil {
		return nil, err
	}
	open.beat = wire.NewBeat(open.wire, r.s.Clock, wire.Silence, []byte("PING\r\n"))
	open.uncut = context.AfterFunc(ctx, func() { open.Cut(messaging.ErrClosed) })
	return open, nil
}

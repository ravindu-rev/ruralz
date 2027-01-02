// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/nats-io/nats.go"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// line is a connection to one server.
type line struct {
	clk clock.Clock
	// inbox is what the subjects begin with at which the server answers the
	// client; empty for one that asks nothing.
	inbox string
	// denied is told the subject of each message that the Node may not publish,
	// deaf that the server takes a subscription from it, and ponged each PONG
	// before the library gets it. Each may be nil.
	denied func(subject string, cause error)
	deaf   func()
	ponged func()
	// wire and lib are set when the connection is open.
	wire *wire.Conn
	lib  *nats.Conn
	// clear says that the connection has no TLS, and doubtful that the first INFO
	// came before TLS: anybody on the way can have written it.
	clear, doubtful bool

	mu sync.Mutex
	// greeted says that the first INFO came, and signedIn that the server has
	// taken the sign-in.
	greeted, signedIn bool
	// noInbox is why the server lets the client not listen at inbox.
	noInbox error
	// told are the addresses of the servers of the cluster.
	told []string
	// leaves is closed when the server says that it shuts down.
	leaves chan struct{}
}

func newLine(clk clock.Clock, inbox string) *line {
	return &line{clk: clk, inbox: inbox, leaves: make(chan struct{})}
}

// inform takes the INFO of the server, which it sends again when the cluster
// changes or it shuts down. It returns why the connection ends with it.
func (l *line) inform(text []byte) error {
	var says info
	if err := json.Unmarshal(text, &says); err != nil {
		return fmt.Errorf("%w: %w", errProtocol, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// The library would go on and show the credentials.
	if l.clear && !l.greeted && says.TLSRequired {
		return &messaging.Error{Kind: resilience.KindTLS, Err: errNeedsTLS}
	}
	if l.greeted || !l.doubtful {
		l.told = says.ConnectURLs
	}
	l.greeted = true
	if says.LameDuck {
		select {
		case <-l.leaves:
		default:
			close(l.leaves)
		}
	}
	return nil
}

// cluster returns the addresses of the servers of the cluster, as far as the
// server told them.
func (l *line) cluster() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.told
}

// complain takes an error of the server and returns why the connection ends
// with it. It goes on after a missing permission, which names a subject.
func (l *line) complain(text string) error {
	if quoted, ok := strings.CutPrefix(text, noPublish); ok {
		if subject, ok := subjectOf(quoted); ok && l.denied != nil {
			l.denied(subject, said(text))
		}
		return nil
	}
	if strings.HasPrefix(text, noSubscribe) || strings.EqualFold(text, "maximum subscriptions exceeded") {
		l.mu.Lock()
		l.noInbox = messaging.Refused(messaging.ReasonSignIn, fmt.Errorf("%w: %w", errNoInbox, said(text)))
		l.mu.Unlock()
		if l.deaf != nil {
			l.deaf()
		}
		return nil
	}
	if strings.HasPrefix(text, violation) {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return farewell(text, l.signedIn)
}

// refused returns why the library could not sign in with err: what the server
// said, or that it cannot check an NKey.
func (l *line) refused(err error) error {
	var known *messaging.Error
	switch {
	case errors.As(l.wire.Err(), &known):
		return known
	case errors.Is(err, nats.ErrNkeysNotSupported):
		return messaging.Refused(messaging.ReasonSignIn, err)
	}
	return err
}

// accepted says that the server has taken the sign-in.
func (l *line) accepted() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.signedIn = true
}

// allowed returns once the server has dealt with the subscriptions of the
// client, and why it refused one: it says so later and only in an error.
func (l *line) allowed(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, forever) // The library takes none without an end.
	defer cancel()
	if err := l.lib.FlushWithContext(ctx); err != nil {
		return l.refused(err)
	}
	return l.unheard()
}

// unheard returns why the client does not hear what the server answers it, and
// nil when it does.
func (l *line) unheard() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.noInbox
}

// Why implements wire.Session.
func (l *line) Why() *messaging.Error {
	err := l.wire.Err()
	if err == nil {
		return nil
	}
	var known *messaging.Error
	if errors.As(err, &known) {
		return known
	}
	if last := l.lib.LastError(); last != nil && errors.Is(err, wire.ErrClosed) {
		err = last // The library ended it.
	}
	return wire.Broken(err)
}

// Cut implements wire.Session.
func (l *line) Cut(cause error) { l.wire.Fail(cause) }

// close ends the connection and waits until it holds no message any more, also
// when the library panics.
func (l *line) close() {
	defer l.wire.Wait()
	defer func() { _ = l.wire.Close() }()
	if l.lib != nil {
		l.lib.Close()
	}
}

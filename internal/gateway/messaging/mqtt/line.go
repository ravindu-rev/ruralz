// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
)

const (
	pingreq    = packets.PINGREQ << 4
	disconnect = packets.DISCONNECT << 4
)

// line is a connection to one broker.
type line struct {
	clk clock.Clock
	// patience bounds how long the last packet may take to go out.
	patience time.Duration

	// wire is set when the connection is open, and watch reads it for the library.
	wire  *wire.Conn
	watch *watch
	// signedIn says that the library reads the connection. left is closed when it
	// reads no more and nothing of it runs any longer, because of fault.
	signedIn bool
	once     sync.Once
	left     chan struct{}
	fault    error

	// every is how often to ping the broker.
	every time.Duration
	// parting is the reason code with which the client leaves.
	parting byte
}

func newLine(clk clock.Clock, patience time.Duration) *line {
	return &line{clk: clk, patience: patience, left: make(chan struct{})}
}

// greet takes what the CONNACK says to every client. The broker may have given the
// client another ID, which changes nothing: no session outlives the connection.
func (l *line) greet(ack *paho.Connack) {
	alive := keepAlive
	if p := ack.Properties; p != nil && p.ServerKeepAlive != nil {
		alive = time.Duration(*p.ServerKeepAlive) * time.Second
	}
	l.every = every(alive)
	l.signedIn = true
}

// every returns how often a broker is pinged that has to hear of the client
// within keepAlive; zero is a broker that waits without end.
func every(keepAlive time.Duration) time.Duration {
	if keepAlive == 0 {
		return wire.Silence
	}
	return min(wire.Silence, keepAlive/2)
}

// beat returns what finds out that the broker is gone without a word.
func (l *line) beat() *wire.Beat {
	return wire.NewBeat(l.wire, l.clk, l.every, []byte{pingreq, 0})
}

// refused returns why the library could not sign in with err.
func (l *line) refused(err error) error {
	if why := l.wire.Err(); why != nil && !errors.Is(why, errGaveUp) {
		return why
	}
	return fmt.Errorf("%w: %w", errProtocol, err)
}

// leave takes the error with which the library ends.
func (l *line) leave(err error) {
	l.once.Do(func() {
		l.fault = err
		close(l.left)
	})
}

// Why implements wire.Session.
func (l *line) Why() *messaging.Error {
	err := l.wire.Err()
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errGaveUp):
		<-l.left
		err = fmt.Errorf("%w: %w", errProtocol, l.fault)
	}
	var known *messaging.Error
	if errors.As(err, &known) {
		return known
	}
	return wire.Broken(err)
}

// Cut implements wire.Session.
func (l *line) Cut(cause error) { l.wire.Fail(cause) }

// errSlow is the cause when the last packet of the client does not go out.
var errSlow = errors.New("the broker reads nothing any more")

// close says farewell to a broker that is still there, unless ctx has ended, ends
// the connection and waits until it holds no message any more.
func (l *line) close(ctx context.Context) {
	if l.signedIn && l.wire.Err() == nil {
		last := []byte{disconnect, 0}
		if l.parting != packets.DisconnectNormalDisconnection {
			last = []byte{disconnect, 1, l.parting}
		}
		l.wire.Send(func() {}, last)
		ctx, free := wire.Within(ctx, l.clk, l.patience, errSlow)
		if err := l.wire.Flush(ctx); err != nil {
			l.wire.Fail(err)
		}
		free()
	}
	_ = l.wire.Close()
	l.wire.Wait()
	if l.signedIn {
		<-l.left
	}
}

// pieces takes a packet as it is written, without a copy. The library makes each
// piece for the packet alone, apart from the payload, which stays what it is.
type pieces [][]byte

// Write implements io.Writer.
func (s *pieces) Write(p []byte) (int, error) {
	*s = append(*s, p)
	return len(p), nil
}

// take returns what p is on the wire, where it has been written once without an
// error.
func take(p io.WriterTo) [][]byte {
	s := make(pieces, 0, 4)
	_, _ = p.WriteTo(&s)
	return s
}

// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// forever stands for the time limits of the library, which takes them from the
// time of day. The client bounds each exchange on its own clock and ends the
// connection then, and the library with it.
const forever = 24 * time.Hour

// inboxes is what the subjects begin with at which a Node gets its
// confirmations and its messages. An operator can permit it alone.
const inboxes = "_INBOX.ruralz."

var (
	errNoTLS     = errors.New("the server offers no TLS")
	errNeedsTLS  = errors.New("the server takes no connection without TLS")
	errNoHeaders = errors.New("the server is older than NATS 2.2 and knows no headers")
	errNoInbox   = errors.New("the user may not subscribe to " + inboxes + ">, where the answers of the server come")
)

// info is what the client reads in the INFO of a server.
type info struct {
	TLSRequired  bool `json:"tls_required"`
	TLSAvailable bool `json:"tls_available"`
	// ConnectURLs are the addresses of the servers of the cluster.
	ConnectURLs []string `json:"connect_urls"`
	// LameDuck says that the server shuts down.
	LameDuck bool `json:"ldm"`
}

// dialer connects to servers and signs in, for a client that publishes and for
// one that consumes.
type dialer struct {
	*messaging.Connection
	login login
	// largest is the largest message that a server may send.
	largest int
}

// open connects to the server at address, signs in and calls listen, which
// subscribes. In l, whose calls get what the server says from the first line on,
// it sets the connection. The error is an *messaging.Error or the cause of ctx,
// and then nothing stays open.
func (d *dialer) open(ctx context.Context, address string, l *line, listen func(ctx context.Context) error) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return &messaging.Error{Kind: resilience.KindConnect, Err: err}
	}
	over, err := d.Dial(ctx, "tcp", address)
	if err != nil {
		return messaging.Failed(ctx, err, resilience.StageDial)
	}
	in := io.Reader(over)
	if l.clear = d.TLS == nil; !l.clear {
		g := &greeted{Conn: over, from: bufio.NewReader(over)}
		if over, err = d.Secure(ctx, g, host); err != nil {
			return err
		}
		l.doubtful = g.hello != nil
		in = io.MultiReader(bytes.NewReader(g.hello), over)
	}
	w := &watch{largest: d.largest, info: l.inform, complain: l.complain, pong: l.ponged}
	l.wire = wire.New(d.Connection, over, in, w.see)
	err = wire.Exchange(ctx, d.Connection, l.wire.Fail, func() error {
		lib, err := d.options(l.wire).Connect()
		if err != nil {
			return l.refused(err)
		}
		l.lib = lib
		l.accepted()
		return listen(ctx)
	})
	if err != nil {
		l.close()
	}
	return err
}

// greeted is a connection on which TLS begins. A server of NATS says its INFO
// before that, in cleartext, unless it has handshake_first. The client sends the
// beginning of TLS at once, which suits both, and a greeted keeps the INFO from
// its TLS.
type greeted struct {
	net.Conn
	from *bufio.Reader
	// begun says that the first bytes were read, and hello is the INFO, with its
	// line end; nil for a server that began with TLS.
	begun bool
	hello []byte
}

// The types of the TLS records that can come first.
const (
	recordAlert     = 0x15
	recordHandshake = 0x16
)

// Read implements net.Conn for TLS.
func (g *greeted) Read(p []byte) (int, error) {
	if !g.begun {
		if err := g.begin(); err != nil {
			return 0, err
		}
		g.begun = true
	}
	return g.from.Read(p)
}

// begin reads the INFO of a server that says it, and fails for one that offers
// no TLS.
func (g *greeted) begin() error {
	first, err := g.from.Peek(1)
	if err != nil {
		return err
	}
	if first[0] == recordHandshake || first[0] == recordAlert {
		return nil
	}
	line, err := firstLine(g.from)
	if err != nil {
		return err
	}
	says, err := readInfo(line)
	if err != nil {
		return err
	}
	if !says.TLSRequired && !says.TLSAvailable {
		return &messaging.Error{Kind: resilience.KindTLS, Err: errNoTLS}
	}
	g.hello = line
	return nil
}

// firstLine reads the first line of a server.
func firstLine(from *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, err := from.ReadSlice('\n')
		line = append(line, part...)
		switch {
		case len(line) > longestLine:
			return nil, errLine
		case err == nil:
			return line, nil
		case !errors.Is(err, bufio.ErrBufferFull):
			return nil, err
		}
	}
}

// readInfo reads the INFO of line. A server that is full says so in its place.
func readInfo(line []byte) (info, error) {
	var says info
	verb, rest, _ := strings.Cut(strings.TrimRight(string(line), "\r\n"), " ")
	switch strings.ToUpper(verb) {
	case "INFO":
		if err := json.Unmarshal([]byte(rest), &says); err != nil {
			return info{}, fmt.Errorf("%w: %w", errProtocol, err)
		}
		return says, nil
	case "-ERR":
		return info{}, farewell(strings.Trim(strings.TrimSpace(rest), "'"), false)
	}
	return info{}, fmt.Errorf("%w: %.40q", errProtocol, line)
}

// options returns the settings of the library, which gets a connection that is
// open and never connects again by itself.
func (d *dialer) options(over *wire.Conn) *nats.Options {
	o := nats.GetDefaultOptions()
	// The library needs an address and never uses it.
	o.Url = "nats://server:4222"
	o.CustomDialer = handed{over}
	o.SkipHostLookup = true
	o.IgnoreDiscoveredServers = true
	o.AllowReconnect = false
	o.ReconnectBufSize = -1
	o.Timeout = forever
	o.PingInterval = 0
	o.Name = "ruralz-" + d.Node
	// Without it the library writes to the standard error stream.
	o.AsyncErrorCB = func(*nats.Conn, *nats.Subscription, error) {}
	d.login.use(&o)
	return &o
}

// handed is the dialer of the library: it hands over a connection that is open
// and has the TLS that it needs.
type handed struct{ over *wire.Conn }

// Dial implements nats.CustomDialer.
func (h handed) Dial(string, string) (net.Conn, error) { return h.over, nil }

// SkipTLSHandshake tells the library that TLS is not its concern.
func (h handed) SkipTLSHandshake() bool { return true }

// reachable returns those of the addresses that a cluster tells to which the
// client may go: without TLS it shows its credentials to the loopback interface
// alone (docs/architecture/08-security-and-identity.md).
func (d *dialer) reachable(told []string) []string {
	var to []string
	for _, a := range told {
		host, _, err := net.SplitHostPort(a)
		if err != nil {
			continue
		}
		if d.TLS == nil && !d.login.none() {
			if ip, err := netip.ParseAddr(host); err != nil || !ip.IsLoopback() {
				continue
			}
		}
		to = append(to, a)
	}
	return to
}

// newInbox returns the beginning of the reply subjects of one connection, which
// nobody can guess.
func newInbox() string { return inboxes + rand.Text() + "." }

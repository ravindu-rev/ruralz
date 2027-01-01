// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats-server/v2/server/ats"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
)

// TestMain starts the clock that the servers of a process have in common. It has a
// goroutine, for which the bubble whose server came first would wait until all others are
// through.
func TestMain(m *testing.M) {
	ats.Register()
	m.Run()
}

// fresh empties the pool in which the library keeps its timers for the whole process, since
// one of another bubble of testing/synctest is of no use in this one. The second collection
// takes what the first one leaves. For this pool no test of the package runs beside another.
func fresh() {
	runtime.GC()
	runtime.GC()
}

// run starts a server with o that has no listener. A door and a tap lead to it in memory, so
// a test with it can run in a bubble of testing/synctest.
func run(t *testing.T, o *server.Options) *server.Server {
	t.Helper()
	o.DontListen = true
	return start(t, o)
}

// listening starts a server with o on a free port of the loopback interface, for TLS as a
// client of another process finds it. No test with it can run in a bubble.
func listening(t *testing.T, o *server.Options) *server.Server {
	t.Helper()
	o.Host, o.Port = "127.0.0.1", server.RANDOM_PORT
	return start(t, o)
}

func start(t *testing.T, o *server.Options) *server.Server {
	t.Helper()
	fresh()
	o.NoLog, o.NoSigs = true, true
	if o.JetStream {
		o.StoreDir = t.TempDir()
	}
	s, err := server.NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	t.Cleanup(func() {
		s.Shutdown()
		s.WaitForShutdown()
	})
	if !s.ReadyForConnections(wiretest.Patience) {
		t.Fatal("the server never started")
	}
	return s
}

// addressOf returns the address at which a door finds s.
func addressOf(s *server.Server) string { return s.Name() + ":4222" }

// door is the way of a client to the servers of run. It can be shut, which also ends
// the connections.
type door struct {
	mu    sync.Mutex
	shut  bool
	conns []net.Conn
	// to has the servers by their address.
	to map[string]*server.Server
}

func doorTo(servers ...*server.Server) *door {
	d := &door{to: map[string]*server.Server{}}
	for _, s := range servers {
		d.to[addressOf(s)] = s
	}
	return d
}

func (d *door) dial(_ context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.to[address]
	if s == nil || d.shut {
		return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused")}
	}
	c, err := s.InProcessConn()
	if err != nil {
		return nil, err
	}
	d.conns = append(d.conns, c)
	return c, nil
}

func (d *door) set(shut bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.shut = shut
	if shut {
		for _, c := range d.conns {
			_ = c.Close()
		}
		d.conns = nil
	}
}

// guard is the sign-in of a server that can refuse the clients of a Node.
type guard struct{ refuse atomic.Bool }

// Check implements server.Authentication.
func (g *guard) Check(c server.ClientAuthentication) bool {
	return !g.refuse.Load() || !strings.HasPrefix(c.GetOpts().Name, "ruralz-")
}

// arrival is a message as it came, with its headers in order.
type arrival struct {
	messaging.Message
	reply, stream string
}

// tap is a client of its own, which reads messages as they are on the wire. It
// can answer them as a stream does.
type tap struct {
	conn net.Conn
	wmu  sync.Mutex

	mu   sync.Mutex
	got  []arrival
	mute bool
	due  []string
	// answer returns the reply to a message, and "" for none.
	answer func(a *arrival) string
}

// listenAt returns a tap on subject at s. A nil answer confirms nothing.
func listenAt(t *testing.T, s *server.Server, subject string, answer func(a *arrival) string) *tap {
	t.Helper()
	conn, err := s.InProcessConn()
	if err != nil {
		t.Fatal(err)
	}
	w := &tap{conn: conn, answer: answer}
	from := bufio.NewReader(conn)
	if _, err := from.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	w.send(t, "CONNECT {\"verbose\":false,\"headers\":true,\"name\":\"tap\"}\r\nSUB "+subject+" 1\r\nPING\r\n")
	if line, err := from.ReadString('\n'); err != nil || line != "PONG\r\n" {
		t.Fatalf("the server answers %q, %v", line, err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		w.read(from)
	}()
	t.Cleanup(func() {
		_ = conn.Close()
		<-ended
	})
	return w
}

func (w *tap) send(t *testing.T, s string) {
	t.Helper()
	if err := w.write(s); err != nil {
		t.Fatal(err)
	}
}

func (w *tap) write(s string) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	_, err := io.WriteString(w.conn, s)
	return err
}

func (w *tap) read(from *bufio.Reader) {
	for {
		line, err := from.ReadString('\n')
		if err != nil {
			return
		}
		f := strings.Fields(line)
		switch f[0] {
		case "PING":
			_ = w.write("PONG\r\n")
		case "MSG", "HMSG":
			a, err := arrived(from, f)
			if err != nil {
				return
			}
			w.take(a)
		}
	}
}

// arrived reads the message that the fields of its first line announce.
func arrived(from io.Reader, f []string) (*arrival, error) {
	total, err := strconv.Atoi(f[len(f)-1])
	if err != nil {
		return nil, err
	}
	head, fixed := 0, 4
	if f[0] == "HMSG" {
		fixed = 5
		if head, err = strconv.Atoi(f[len(f)-2]); err != nil {
			return nil, err
		}
	}
	all := make([]byte, total+2)
	if _, err := io.ReadFull(from, all); err != nil {
		return nil, err
	}
	a := &arrival{Message: messaging.Message{Topic: f[1], Value: all[head:total]}}
	if len(f) > fixed {
		a.reply = f[3]
	}
	lines := strings.Split(strings.TrimSuffix(string(all[:head]), "\r\n\r\n"), "\r\n")
	for _, l := range lines[1:] {
		name, value, _ := strings.Cut(l, ": ")
		switch name {
		case "Nats-Msg-Id":
			a.ID = value
		case "Nats-Expected-Stream":
			a.stream = value
		default:
			a.Headers = append(a.Headers, messaging.Header{Name: name, Value: value})
		}
	}
	return a, nil
}

func (w *tap) take(a *arrival) {
	w.mu.Lock()
	w.got = append(w.got, *a)
	reply := ""
	if w.answer != nil && a.reply != "" {
		if body := w.answer(a); body != "" {
			reply = fmt.Sprintf("PUB %s %d\r\n%s\r\n", a.reply, len(body), body)
		}
	}
	if w.mute {
		w.due = append(w.due, reply)
		reply = ""
	}
	w.mu.Unlock()
	if reply != "" {
		_ = w.write(reply)
	}
}

func (w *tap) setMute(mute bool) {
	w.mu.Lock()
	w.mute = mute
	due := strings.Join(w.due, "")
	if !mute {
		w.due = nil
	}
	w.mu.Unlock()
	if !mute && due != "" {
		_ = w.write(due)
	}
}

func (w *tap) arrivals() []arrival {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.got)
}

func (w *tap) messages() []messaging.Message {
	var all []messaging.Message
	for _, a := range w.arrivals() {
		all = append(all, a.Message)
	}
	return all
}

// stored is the PubAck of a stream.
func stored(*arrival) string { return `{"stream":"ORDERS","seq":1}` }

// producer returns the settings of a client that goes through d to address.
func producer(d *door, clk *clocktest.Fake, address ...string) messaging.Producer {
	p := wiretest.Producer(clk, d.dial, address...)
	// Tests let the clock go on while the client connects.
	p.ConnectTimeout, p.HandshakeTimeout = time.Hour, time.Hour
	return p
}

// outside returns the settings of a client of s, which is listening.
func outside(s *server.Server, clk *clocktest.Fake) messaging.Producer {
	p := producer(nil, clk, s.Addr().String())
	p.Dial = new(net.Dialer).DialContext
	return p
}

// open opens a client with p that is closed at the end of the test.
func open(t *testing.T, p messaging.Producer) (messaging.Publisher, *wiretest.States) {
	t.Helper()
	return wiretest.Open(t, Open, p)
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync/atomic"

	"github.com/go-git/go-git/v5/plumbing/transport"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// rehost returns a host key callback that always checks the host and port
// of remote. The SSH client names whatever it dialed, which the relay and
// an ssh_config file on the machine can change; the process configuration
// alone says which server a repository is on.
func rehost[K any](check func(string, net.Addr, K) error, remote config.Remote) func(string, net.Addr, K) error {
	address := remote.Address()
	placeholder := &net.TCPAddr{IP: net.IPv4zero, Port: int(remote.Port)}
	return func(_ string, _ net.Addr, key K) error {
		if err := check(address, placeholder, key); err != nil {
			return fmt.Errorf("%w: %w", errHostKey, err)
		}
		return nil
	}
}

// relay is a SOCKS5 proxy on the loopback interface for one SSH connection
// (RFC 1928, RFC 1929). go-git's SSH client handshakes without a context or
// a deadline and dials by the process environment and the user's
// ssh_config; through the relay it reaches only the one server a repository
// is on, within a byte budget, and the connection ends with the context.
type relay struct {
	ln             net.Listener
	user, password string
	target         string
	dialer         net.Dialer
	budget         int64

	parts *goroutine.Group
	// failed is why the relay ended the connection, when it did.
	failed atomic.Pointer[error]
}

// startRelay starts a relay to target that lets the server send at most
// budget bytes. close stops it; so does the end of ctx, and a panic of the
// relay.
func startRelay(ctx context.Context, target string, budget int64) (*relay, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		if ln, err = lc.Listen(ctx, "tcp", "[::1]:0"); err != nil {
			return nil, err
		}
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		_ = ln.Close()
		return nil, err
	}
	r := &relay{ln: ln, user: hex.EncodeToString(secret[:16]), password: hex.EncodeToString(secret[16:]), target: target, budget: budget}
	r.parts, ctx = goroutine.NewGroup(ctx)
	r.parts.Go(func() {
		<-ctx.Done()
		_ = ln.Close()
	})
	r.parts.Go(func() { r.serve(ctx) })
	return r, nil
}

// proxy returns the options that make go-git dial through the relay.
func (r *relay) proxy() transport.ProxyOptions {
	return transport.ProxyOptions{URL: "socks5://" + r.ln.Addr().String(), Username: r.user, Password: r.password}
}

// err returns why the relay ended the connection, or nil.
func (r *relay) err() error {
	if p := r.failed.Load(); p != nil {
		return *p
	}
	return nil
}

// close stops the relay, closes its connection and waits for both. A panic of
// the relay goes on here: in the exchange that the relay was for.
func (r *relay) close() { r.parts.Stop() }

// serve accepts connections until one authenticates, and relays that one.
func (r *relay) serve(ctx context.Context) {
	for {
		conn, err := r.ln.Accept()
		if err != nil {
			return
		}
		if done := r.handle(ctx, conn); done {
			return
		}
	}
}

// handle serves one client connection; done is false when it was not the
// SSH client's, so the relay waits for the next one.
func (r *relay) handle(ctx context.Context, client net.Conn) (done bool) {
	conns, ctx := goroutine.NewGroup(ctx)
	defer conns.Stop()
	conns.Go(func() {
		<-ctx.Done()
		_ = client.Close()
	})
	if err := r.greet(client); err != nil {
		return false
	}
	server, err := r.dialer.DialContext(ctx, "tcp", r.target)
	if err != nil {
		r.failed.CompareAndSwap(nil, &err)
		// 0x05 is connection refused: the client then fails at once.
		_, _ = client.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return true
	}
	conns.Go(func() {
		<-ctx.Done()
		_ = server.Close()
	})
	if _, err := client.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return true
	}
	conns.Go(func() {
		// The client's half ends first in a clean session; the server then
		// sends what is left.
		_, _ = io.Copy(server, client)
		if c, ok := server.(*net.TCPConn); ok {
			_ = c.CloseWrite()
		}
	})
	n, _ := io.Copy(client, io.LimitReader(server, r.budget+1))
	if n > r.budget {
		r.failed.CompareAndSwap(nil, &errBudget)
	}
	return true
}

// greet runs the SOCKS5 handshake up to the client's request: user name and
// password authentication, and a CONNECT whose address is ignored, since
// the relay reaches one server.
func (r *relay) greet(c net.Conn) error {
	var head [2]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return err
	}
	methods := make([]byte, head[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return err
	}
	const userPassword = 2
	if head[0] != 5 || !slices.Contains(methods, userPassword) {
		_, _ = c.Write([]byte{5, 0xff})
		return errors.New("not a SOCKS5 client with a password")
	}
	if _, err := c.Write([]byte{5, userPassword}); err != nil {
		return err
	}
	var version [1]byte
	if _, err := io.ReadFull(c, version[:]); err != nil {
		return err
	}
	user, err := readShort(c)
	if err != nil {
		return err
	}
	password, err := readShort(c)
	if err != nil {
		return err
	}
	if version[0] != 1 || subtle.ConstantTimeCompare(user, []byte(r.user))&subtle.ConstantTimeCompare(password, []byte(r.password)) != 1 {
		_, _ = c.Write([]byte{1, 1})
		return errors.New("wrong user or password")
	}
	if _, err := c.Write([]byte{1, 0}); err != nil {
		return err
	}
	var request [4]byte
	if _, err := io.ReadFull(c, request[:]); err != nil {
		return err
	}
	switch request[3] {
	case 1:
		_, err = io.ReadFull(c, make([]byte, net.IPv4len))
	case 3:
		_, err = readShort(c)
	case 4:
		_, err = io.ReadFull(c, make([]byte, net.IPv6len))
	default:
		err = errors.New("unknown address type")
	}
	if err != nil {
		return err
	}
	var port uint16
	if err := binary.Read(c, binary.BigEndian, &port); err != nil {
		return err
	}
	const connect = 1
	if request[0] != 5 || request[1] != connect {
		return errors.New("not a CONNECT request")
	}
	return nil
}

// readShort reads a string with a one-byte length before it.
func readShort(r io.Reader) ([]byte, error) {
	var n [1]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return nil, err
	}
	b := make([]byte, n[0])
	_, err := io.ReadFull(r, b)
	return b, err
}

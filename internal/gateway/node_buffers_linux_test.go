// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
)

// smallWindow is a net.Dialer's and a net.ListenConfig's Control: the kernel
// takes only a few kilobytes that nobody reads, so nearly all that a peer gets
// rid of stays in the Node.
func smallWindow(_, _ string, c syscall.RawConn) error {
	var serr error
	if err := c.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4<<10)
	}); err != nil {
		return err
	}
	return serr
}

// ridOf writes to c until nothing goes out for a while or most bytes did, and
// returns how many did.
func ridOf(c net.Conn, most int) (int, error) {
	// What the kernel at this end holds is not in the Node.
	if err := c.(*net.TCPConn).SetWriteBuffer(16 << 10); err != nil {
		return 0, err
	}
	sent, piece := 0, make([]byte, 16<<10)
	for sent < most {
		if err := c.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			return 0, err
		}
		n, err := c.Write(piece)
		sent += n
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return sent, nil
		}
		if err != nil {
			return 0, err
		}
	}
	return sent, nil
}

// toSend returns how many bytes the kernel holds that this process wrote to the
// peer at port and that have not arrived there.
func toSend(t *testing.T, port int) int {
	t.Helper()
	held := 0
	for _, name := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(name) //nolint:gosec // G304: one of the two files above.
		if err != nil {
			t.Skipf("the kernel does not tell what its sockets hold: %v", err)
		}
		// sl local_address rem_address st tx_queue:rx_queue, each in hexadecimal.
		for line := range strings.Lines(string(b)) {
			f := strings.Fields(line)
			if len(f) < 5 || !strings.HasSuffix(f[2], fmt.Sprintf(":%04X", port)) {
				continue
			}
			tx, _, _ := strings.Cut(f[4], ":")
			n, err := strconv.ParseInt(tx, 16, 64)
			if err != nil {
				t.Fatal(err)
			}
			held += int(n)
		}
	}
	return held
}

// TestUntakenMessages: while one side of an exchange takes nothing, the kernel
// holds little of what the Node wrote to it, and of a response the Upstream gets
// rid of less than a mebibyte before it has to wait, however much more the kernel
// would hold by itself (docs/architecture/03-data-plane.md "Bounded resources").
func TestUntakenMessages(t *testing.T) {
	const size, most, mostToSend = 8 << 20, 1 << 20, 256 << 10
	for _, tt := range []struct {
		name          string
		request       string
		upstreamSends bool
	}{
		{"a response", "GET / HTTP/1.1\r\nHost: orders\r\n\r\n", true},
		{"an upload", "POST / HTTP/1.1\r\nHost: orders\r\nContent-Length: " + strconv.Itoa(size) + "\r\n\r\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lc := net.ListenConfig{Control: smallWindow}
			ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			f := newFixture(t, ln.Addr().String())
			n := startNode(t, f.env(nil))
			n.eventually("/readyz ready", func() bool {
				code, _, _ := get(t.Context(), "http://127.0.0.1:"+strconv.Itoa(f.adminPort)+admin.PathReadyz, false)
				return code == http.StatusOK
			})
			d := net.Dialer{Control: smallWindow}
			client, err := d.DialContext(t.Context(), "tcp", "127.0.0.1:"+strconv.Itoa(f.webPort))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(client, tt.request); err != nil {
				t.Fatal(err)
			}

			// The Upstream takes the head of the request, and nothing of its body.
			type result struct {
				sent int
				err  error
			}
			sent, over := make(chan result, 1), make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				c, err := ln.Accept()
				if err != nil {
					sent <- result{err: err}
					return
				}
				defer func() { _ = c.Close() }()
				if _, err = http.ReadRequest(bufio.NewReaderSize(c, 16)); err == nil && tt.upstreamSends {
					_, err = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: "+strconv.Itoa(size)+"\r\n\r\n")
				}
				if err != nil {
					sent <- result{err: err}
				} else if tt.upstreamSends {
					n, err := ridOf(c, size)
					sent <- result{n, err}
				}
				<-over
			})
			defer func() {
				close(over)
				_, _ = client.Close(), ln.Close()
				wg.Wait()
			}()
			taker := client.LocalAddr()
			if !tt.upstreamSends {
				taker = ln.Addr()
				n, err := ridOf(client, size)
				sent <- result{n, err}
			}
			select {
			case r := <-sent:
				if r.err != nil {
					t.Fatal(r.err)
				}
				// What the kernel holds of an upload on its way in has no bound here.
				if tt.upstreamSends && r.sent > most {
					t.Errorf("%d bytes went out while nobody took any, want less than %d", r.sent, most)
				}
				t.Logf("%d bytes went out while nobody took any", r.sent)
			case <-time.After(realBound):
				t.Fatal("the Upstream got no request")
			}
			// The Node writes on for a moment until the kernel takes no more.
			held := 0
			for end := time.Now().Add(realBound); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
				before := held
				if held = toSend(t, taker.(*net.TCPAddr).Port); held > 0 && held == before {
					break
				}
			}
			if held == 0 || held > mostToSend {
				t.Errorf("the kernel holds %d bytes for a peer that takes nothing, want at most %d", held, mostToSend)
			}
			t.Logf("the kernel holds %d bytes for a peer that takes nothing", held)
		})
	}
}

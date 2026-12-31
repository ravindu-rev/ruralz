// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	h3log "github.com/quic-go/quic-go/http3/qlog"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/testutils/simnet"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// The count of the request data that waits on a connection: what it takes
// from the events of quic-go, what of it stays when streams end, and the
// close of a connection that holds too much.

// canceled is the code of a client that gives a request up.
const canceled = quic.StreamErrorCode(http3.ErrCodeRequestCanceled)

// unreadAt returns the server's count for qc.
func (w *world) unreadAt(qc *quic.Conn) *unread {
	w.t.Helper()
	w.srv.mu.Lock()
	defer w.srv.mu.Unlock()
	for sc, c := range w.srv.conns {
		if sc.RemoteAddr().String() == qc.LocalAddr().String() {
			return c.unread
		}
	}
	w.t.Fatal("the server does not have the connection")
	return nil
}

// counts returns the memory that u counts, the pieces that wait and the
// streams it has a record of.
func counts(u *unread) (memory, pieces, records int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, s := range u.inflows {
		pieces += s.pieces
	}
	return u.memory, pieces, len(u.inflows)
}

// sendPieces writes n pieces of size bytes on str, each in a packet of its
// own.
func sendPieces(t *testing.T, str *quic.Stream, n, size int) {
	t.Helper()
	b := make([]byte, size)
	for range n {
		if _, err := str.Write(b); err != nil {
			t.Fatalf("write a piece: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}

// lostToServer drops the packets to the server that lost picks.
func (w *world) lostToServer(lost func(simnet.Packet) bool) {
	drop := func(p simnet.Packet) bool { return p.To.String() == w.addr.String() && lost(p) }
	w.router.drop.Store(&drop)
}

// raise sets most to n where that is higher. Others may do so at the same time.
func raise(most *atomic.Int64, n int) {
	for {
		if m := most.Load(); int64(n) <= m || most.CompareAndSwap(m, int64(n)) {
			return
		}
	}
}

// came returns the event of a packet with frames in it.
func came(frames ...any) qlog.PacketReceived {
	ev := qlog.PacketReceived{}
	for _, f := range frames {
		ev.Frames = append(ev.Frames, qlog.Frame{Frame: f})
	}
	return ev
}

// piece returns the frame of a piece of n bytes.
func piece(id quic.StreamID, offset, n int64) *qlog.StreamFrame {
	return &qlog.StreamFrame{StreamID: id, Offset: offset, Length: n}
}

// TestPieceMemory compares what pieces take in the heap with what they count
// for: while they wait, and once they were read, when the stream keeps its
// table.
func TestPieceMemory(t *testing.T) {
	if raceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	for _, tt := range []struct{ size, pieces, streams int }{
		{1, 2000, 1}, {64, 2000, 1}, {127, 2000, 1}, {128, 2000, 1}, {1000, 250, 4},
	} {
		t.Run(fmt.Sprintf("%d bytes", tt.size), func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				w.start(func(_ http.ResponseWriter, r *http.Request) {
					<-w.held
					_, _ = io.Copy(io.Discard, r.Body)
				})
				qc := w.raw(t)
				strs := make([]*quic.Stream, tt.streams)
				for i := range strs {
					strs[i] = openRaw(t, qc, append(headers(http.MethodPost, "/"), 0, 0x80, 0x10, 0, 0)) // DATA, 1 MiB
				}
				time.Sleep(time.Second)
				u := w.unreadAt(qc)
				counted, begun, _ := counts(u)
				held := allocs.InUse()
				// check has the heap between low and high tenths of the count.
				check := func(when string, pieces int, low, high int64) {
					t.Helper()
					time.Sleep(time.Second)
					heap := allocs.InUse() - held
					memory, waiting, _ := counts(u)
					if waiting != pieces {
						t.Errorf("%s: %d pieces wait, want %d", when, waiting, pieces)
					}
					if count := int64(memory - counted); heap*10 < count*low || heap*10 > count*high {
						t.Errorf("%s: %d bytes in the heap, counted as %d", when, heap, count)
					}
				}
				for _, str := range strs {
					sendPieces(t, str, tt.pieces, tt.size)
				}
				check("waiting", begun+tt.pieces*tt.streams, 9, 11)
				w.release()
				check("read", 0, 5, 15)
			})
		})
	}
}

// TestCountingRules feeds the count single events.
func TestCountingRules(t *testing.T) {
	const small, large = pieceHead + 100, pieceHead + pieceBuffer // of 100 bytes, and of 1000
	limit := func(s *qlog.MaxStreamDataFrame) qlog.PacketSent {
		return qlog.PacketSent{Frames: []qlog.Frame{{Frame: s}}}
	}
	for _, tt := range []struct {
		name string
		do   func(u *unread)
		want int
	}{
		{"a piece waits", func(u *unread) {
			u.RecordEvent(came(piece(0, 0, 100)))
		}, pieceEntry + small},
		{"a longer piece takes a buffer", func(u *unread) {
			u.RecordEvent(came(piece(0, 0, smallPiece)))
		}, pieceEntry + large},
		{"a piece counts until all of it was read", func(u *unread) {
			u.RecordEvent(came(piece(0, 0, 100)))
			u.advance(0, 99)
		}, pieceEntry + small},
		{"the table stays when the piece is gone", func(u *unread) {
			u.RecordEvent(came(piece(0, 0, 100)))
			u.advance(0, 100)
		}, pieceEntry},
		{"the table has room for the most pieces that waited", func(u *unread) {
			u.RecordEvent(came(piece(0, 0, 100), piece(0, 100, 100), piece(0, 200, 100)))
			u.advance(0, 300)
			u.RecordEvent(came(piece(0, 300, 100), piece(0, 400, 100)))
		}, 3*pieceEntry + 2*small},
		{"a piece behind a gap waits", func(u *unread) {
			u.RecordEvent(came(piece(0, 500, 100)))
		}, pieceEntry + small},
		{"a piece that came twice counts twice", func(u *unread) {
			u.RecordEvent(came(piece(0, 0, 100)))
			u.RecordEvent(came(piece(0, 0, 100)))
		}, 2 * (pieceEntry + small)},
		{"a piece that was read does not count", func(u *unread) {
			u.RecordEvent(came(piece(0, 0, 100)))
			u.advance(0, 100)
			u.RecordEvent(came(piece(0, 0, 100)))
		}, pieceEntry},
		{"a frame without data is no piece", func(u *unread) {
			u.RecordEvent(came(&qlog.StreamFrame{StreamID: 0, Fin: true}))
		}, 0},
		{"pieces go by the block", func(u *unread) {
			for i := range int64(5) {
				u.RecordEvent(came(piece(0, i*1000, 1000)))
			}
			u.advance(0, blockSize+500)
		}, 5*pieceEntry + 3*large},
		{"a window that grew tells what was read", func(u *unread) {
			for i := range int64(5) {
				u.RecordEvent(came(piece(0, i*1000, 1000)))
			}
			u.RecordEvent(limit(&qlog.MaxStreamDataFrame{StreamID: 0, MaximumStreamData: MaxStreamWindow + blockSize + 500}))
		}, 5*pieceEntry + 3*large},
		{"the blocks go around", func(u *unread) {
			for i := range int64(1000) { // four windows, with never more than two blocks unread
				u.RecordEvent(came(piece(0, i*1000, 1000)))
				u.advance(0, max(500, min(i, 1)*1000))
			}
		}, 4*pieceEntry + large},
		{"a frame reports what was read of its stream", func(u *unread) {
			u.RecordEvent(came(piece(0, 0, 100), piece(0, 100, 100)))
			u.RecordEvent(h3log.FrameParsed{StreamID: 0, Raw: h3log.RawInfo{Length: 102, PayloadLength: 100}, Frame: h3log.Frame{Frame: h3log.HeadersFrame{}}})
			u.RecordEvent(h3log.FrameParsed{StreamID: 0, Raw: h3log.RawInfo{Length: 98, PayloadLength: 95}, Frame: h3log.Frame{Frame: h3log.DataFrame{}}})
			u.advance(0, 94)
		}, 2*pieceEntry + 2*small},
		{"and with the last of its content all of it", func(u *unread) {
			u.RecordEvent(came(piece(0, 0, 100), piece(0, 100, 100)))
			u.RecordEvent(h3log.FrameParsed{StreamID: 0, Raw: h3log.RawInfo{Length: 102, PayloadLength: 100}, Frame: h3log.Frame{Frame: h3log.HeadersFrame{}}})
			u.RecordEvent(h3log.FrameParsed{StreamID: 0, Raw: h3log.RawInfo{Length: 98, PayloadLength: 95}, Frame: h3log.Frame{Frame: h3log.DataFrame{}}})
			u.advance(0, 95)
		}, 2 * pieceEntry},
		{"the Node's own streams have no count", func(u *unread) {
			u.RecordEvent(came(piece(1, 0, 100), piece(3, 0, 100)))
		}, 0},
	} {
		u := new(unread)
		tt.do(u)
		if memory, _, _ := counts(u); memory != tt.want {
			t.Errorf("%s: the count is %d, want %d", tt.name, memory, tt.want)
		}
	}
}

// TestLimitLeavesRoom holds MaxUnreadMemory against what clients send: the
// windows full of pieces of the usual size take less than half of it, and a
// stream's window full of messages of any size from 9 bytes on fits.
func TestLimitLeavesRoom(t *testing.T) {
	fill := func(window, size int64) int {
		pieces := int((window + size - 1) / size)
		return pieces * (pieceEntry + pieceMemory(size))
	}
	const usual = 1150 // content in a packet of 1,200 bytes, the smallest that QUIC allows
	if memory := fill(MaxConnWindow, usual); memory > MaxUnreadMemory/2 {
		t.Errorf("a full window of usual packets takes %d bytes, more than half of %d", memory, MaxUnreadMemory)
	}
	for size := int64(9 + 2); size <= usual; size++ { // a DATA frame around each message
		if memory := fill(MaxStreamWindow, size); memory > MaxUnreadMemory {
			t.Errorf("a stream full of pieces of %d bytes takes %d bytes, more than %d", size, memory, MaxUnreadMemory)
		}
	}
}

// TestFullWindows fills the windows of a connection with content that nobody
// reads. The connection stays, far below the limit, and the handlers get all
// of the content once they read.
func TestFullWindows(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		const requests, size = 8, MaxStreamWindow
		var got atomic.Int64
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			<-w.held
			n, _ := io.Copy(io.Discard, r.Body)
			got.Add(n)
			ok(rw, r)
		})
		c := w.dial(t)
		var wg sync.WaitGroup
		for range requests {
			wg.Go(func() {
				if res, err := readReply(c.h3.RoundTrip(c.request(http.MethodPost, "/", bytes.NewReader(make([]byte, size)), nil))); err != nil || res.status != http.StatusOK {
					t.Errorf("the response is %v, %v", res, err)
				}
			})
		}
		time.Sleep(time.Minute)
		memory, pieces, _ := counts(w.unreadAt(c.qc))
		if pieces < MaxConnWindow/1452 || memory > MaxUnreadMemory/2 {
			t.Errorf("%d pieces wait and take %d bytes, want full windows in at most half of %d", pieces, memory, MaxUnreadMemory)
		}
		w.release()
		wg.Wait()
		if got.Load() != requests*size {
			t.Errorf("the handlers read %d bytes, want %d", got.Load(), requests*size)
		}
	})
}

// TestLossyPath has pieces wait behind gaps that a handler cannot read past,
// however fast it is. The connection stays and the content is whole.
func TestLossyPath(t *testing.T) {
	// serve starts a server that sends the content of each request back, and
	// returns a connection to it with its count.
	serve := func(t *testing.T, w *world) (*client, *unread) {
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			if got, err := io.ReadAll(r.Body); err == nil {
				_, _ = rw.Write(got)
			}
		})
		c := w.dial(t)
		time.Sleep(time.Second)
		return c, w.unreadAt(c.qc)
	}
	content := strings.Repeat("0123456789abcde", 200_000) // 3 MB
	t.Run("every tenth packet", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *world) {
			c, u := serve(t, w)
			var sent, waited, most atomic.Int64
			w.lostToServer(func(p simnet.Packet) bool {
				memory, pieces, _ := counts(u)
				raise(&waited, pieces)
				raise(&most, memory)
				return len(p.Data) > 1000 && sent.Add(1)%10 == 0
			})
			if res := c.do(c.request(http.MethodPost, "/", strings.NewReader(content), nil)); res.content != content {
				t.Errorf("%d bytes came back that are not the content", len(res.content))
			}
			if waited.Load() < 10 || most.Load() > MaxUnreadMemory/2 {
				t.Errorf("%d pieces waited and took %d bytes, want some in at most half of %d", waited.Load(), most.Load(), MaxUnreadMemory)
			}
		})
	})
	t.Run("one packet for a while", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *world) {
			c, u := serve(t, w)
			// The connection learns first that it can send fast.
			c.do(c.request(http.MethodPost, "/", strings.NewReader(content), nil))
			const first, size, pieces = 900, 600, 400 // almost the window of a stream
			content := content[:first+size*pieces]
			rs := c.open(methodReport, "/", nil)
			time.Sleep(4 * latency)
			// The packet with the first piece is the only one of its size.
			w.lostToServer(func(p simnet.Packet) bool { return len(p.Data) > 700 })
			for from, to := 0, first; from < len(content); from, to = to, to+size {
				if _, err := io.WriteString(rs, content[from:to]); err != nil {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Microsecond)
			}
			time.Sleep(4 * latency)
			if memory, waiting, _ := counts(u); waiting < pieces || memory > MaxUnreadMemory/2 {
				t.Errorf("%d pieces wait and take %d bytes, want %d in at most half of %d", waiting, memory, pieces, MaxUnreadMemory)
			}
			w.lostToServer(func(simnet.Packet) bool { return false })
			_ = rs.Close()
			if res, err := readReply(rs.ReadResponse()); err != nil || res.content != content {
				t.Errorf("%d bytes came back with %v, want the %d of the content", len(res.content), err, len(content))
			}
		})
	})
}

// TestSmallMessages fills the window of a stream with small messages, which
// the handler reads late: the connection stays and every message comes.
func TestSmallMessages(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			<-w.held
			_, _ = io.Copy(rw, r.Body)
		})
		c := w.dial(t)
		rs := c.open(methodReport, "/", nil)
		const messages = 3900
		var want strings.Builder
		for i := range messages {
			m := fmt.Sprintf("%064d", i)
			want.WriteString(m)
			if _, err := io.WriteString(rs, m); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond)
		}
		_ = rs.Close()
		time.Sleep(time.Minute)
		if memory, pieces, _ := counts(w.unreadAt(c.qc)); pieces < messages || memory > MaxUnreadMemory/2 {
			t.Errorf("%d pieces wait and take %d bytes, want %d in at most half of %d", pieces, memory, messages, MaxUnreadMemory)
		}
		w.release()
		if res, err := readReply(rs.ReadResponse()); err != nil || res.content != want.String() {
			t.Errorf("%d bytes came back with %v, want the %d of the messages", len(res.content), err, want.Len())
		}
	})
}

// TestTooMuchUnread closes a connection with H3_EXCESSIVE_LOAD as soon as its
// unread request data takes more than MaxUnreadMemory. Its requests end, the
// log names the client, its memory is gone, and another connection goes on.
func TestTooMuchUnread(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		ends := make(chan struct{}, 2)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/other" {
				<-w.held
				ok(rw, r)
				return
			}
			<-r.Context().Done()
			ends <- struct{}{}
		})
		other := w.dial(t)
		<-w.admitted
		waiting := other.open(http.MethodGet, "/other", nil)
		_ = waiting.Close()

		held := allocs.InUse()
		// Pieces of 200 bytes, on two streams since a window does not hold as many.
		const size, each = 200, pieceEntry + pieceHead + pieceBuffer
		const fits = MaxUnreadMemory/each - 10
		func() {
			qc := w.raw(t)
			strs := []*quic.Stream{openRaw(t, qc, headers(http.MethodPost, "/")), openRaw(t, qc, headers(http.MethodPost, "/"))}
			for _, str := range strs {
				_, _ = str.Write([]byte{0, 0x80, 0x10, 0, 0}) // DATA, 1 MiB
				sendPieces(t, str, fits/2, size)
			}
			time.Sleep(time.Second)
			if memory, _, _ := counts(w.unreadAt(qc)); memory > MaxUnreadMemory || qc.Context().Err() != nil {
				t.Fatalf("the connection ended with %v at %d bytes, want it open up to %d", qc.Context().Err(), memory, MaxUnreadMemory)
			}
			if grown := allocs.InUse() - held; grown < MaxUnreadMemory*3/4 {
				t.Errorf("%d bytes more are in use, want about %d", grown, MaxUnreadMemory)
			}
			var err error
			for range 40 {
				if _, err = strs[0].Write(make([]byte, size)); err != nil {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if err == nil {
				t.Error("the connection took 40 pieces more")
			}
			if code := closeCode(t, qc); code != http3.ErrCodeExcessiveLoad {
				t.Errorf("the connection was closed with %v, want H3_EXCESSIVE_LOAD", code)
			}
			if log := w.logs.String(); !strings.Contains(log, `"msg":"HTTP/3 connection closed: too much unread request data"`) || !strings.Contains(log, qc.LocalAddr().String()) {
				t.Errorf("the log is %q, want the reason and the client", log)
			}
		}()
		for range 2 {
			<-ends
		}
		if err, _ := ended(<-w.admitted); err == nil || !<-w.served {
			t.Errorf("the connection ended with %v", err)
		}
		time.Sleep(time.Second)
		if left := allocs.InUse() - held; left > MaxUnreadMemory/4 {
			t.Errorf("%d bytes are still in use", left)
		}

		w.release()
		if res, err := readReply(waiting.ReadResponse()); err != nil || res.content != "ok" {
			t.Errorf("the request of the other connection got %v, %v", res, err)
		}
	})
}

// TestKeptRequest checks that a connection leaves none of its memory behind
// when it ends while something still has its request, as a dial to an
// Upstream has it that goes on without the request.
func TestKeptRequest(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		writers, requests := make(chan http.ResponseWriter, 1), make(chan *http.Request, 1)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			writers <- rw
			requests <- r
		})
		held := allocs.InUse()
		const pieces = 1000
		func() {
			qc := w.raw(t)
			str := openRaw(t, qc, headers(http.MethodPost, "/"))
			_, _ = str.Write([]byte{0, 0x80, 0x10, 0, 0}) // DATA, 1 MiB
			sendPieces(t, str, pieces, 200)
			time.Sleep(time.Second)
			if grown := allocs.InUse() - held; grown < pieces*pieceBuffer {
				t.Errorf("%d bytes more are in use, want at least %d", grown, pieces*pieceBuffer)
			}
			_ = qc.CloseWithError(0, "")
		}()
		rw, r := <-writers, <-requests
		<-w.served
		time.Sleep(time.Second)
		if left := allocs.InUse() - held; left > pieces*pieceBuffer/2 {
			t.Errorf("%d bytes are still in use", left)
		}
		if n, err := r.Body.Read(make([]byte, 1)); n != 0 || !errors.Is(err, http.ErrBodyReadAfterClose) {
			t.Errorf("Read after the end = %d, %v, want ErrBodyReadAfterClose", n, err)
		}
		if err := r.Body.Close(); err != nil {
			t.Errorf("Close after the end = %v", err)
		}
		if _, err := rw.Write([]byte("x")); !errors.Is(err, errOver) {
			t.Errorf("Write after the end = %v, want errOver", err)
		}
	})
}

// TestTooMuchUnreadBeforeServe closes a connection that passed the limit
// before it was served as soon as it is.
func TestTooMuchUnreadBeforeServe(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.opts.Handler = http.HandlerFunc(ok)
		w.srv = NewServer(w.opts)
		w.listen()
		qc := w.raw(t)
		c, err := w.ep.Accept()
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			sendPieces(t, openRaw(t, qc, headers(http.MethodPost, "/")), 1250, 200)
		}
		time.Sleep(time.Second)
		if qc.Context().Err() != nil {
			t.Fatal("the connection ended before it was served")
		}
		w.wg.Go(func() { w.served <- w.srv.Serve(c) })
		if code := closeCode(t, qc); code != http3.ErrCodeExcessiveLoad {
			t.Errorf("the connection was closed with %v, want H3_EXCESSIVE_LOAD", code)
		}
		if !<-w.served {
			t.Error("the server did not take the connection")
		}
	})
}

// TestEndedStreams ends streams in each way there is, more of them than a
// connection may have records: none leaves anything in the count.
func TestEndedStreams(t *testing.T) {
	content := data(strings.Repeat("c", 3000))
	// ends waits for the end of the server's half of str.
	ends := func(str *quic.Stream) { _, _ = io.Copy(io.Discard, str) }
	uni := func(t *testing.T, qc *quic.Conn, b []byte) *quic.SendStream {
		str, err := qc.OpenUniStreamSync(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := str.Write(b); err != nil {
			t.Fatal(err)
		}
		return str
	}
	for _, tt := range []struct {
		name string
		use  func(t *testing.T, qc *quic.Conn)
	}{
		{"without content", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, headers(http.MethodGet, "/"))
			_ = str.Close()
			ends(str)
		}},
		{"content that was read", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, frames(headers(http.MethodPost, "/read"), content))
			_ = str.Close()
			ends(str)
		}},
		{"content that was not read", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, frames(headers(http.MethodPost, "/"), content))
			_ = str.Close()
			ends(str)
		}},
		{"content still to come", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, frames(headers(http.MethodPost, "/"), content))
			ends(str)
		}},
		{"trailers", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, frames(headers(http.MethodPost, "/read"), content, trailerFrame("a", "b")))
			_ = str.Close()
			ends(str)
		}},
		{"aborted by the handler", func(t *testing.T, qc *quic.Conn) {
			ends(openRaw(t, qc, frames(headers(http.MethodPost, "/abort"), content)))
		}},
		{"reset in the header section", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, headers(http.MethodPost, "/")[:20])
			time.Sleep(2 * latency)
			str.CancelWrite(canceled)
			ends(str)
		}},
		{"reset in the content", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, frames(headers(http.MethodPost, "/read"), content[:1000]))
			time.Sleep(2 * latency)
			str.CancelWrite(canceled)
			ends(str)
		}},
		{"canceled by the client", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, frames(headers(http.MethodPost, "/read"), content[:1000]))
			time.Sleep(2 * latency)
			str.CancelRead(canceled)
			str.CancelWrite(canceled)
		}},
		{"canceled before its header section", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, nil)
			str.CancelRead(canceled)
			time.Sleep(2 * latency)
			str.CancelWrite(canceled)
		}},
		{"header section too large", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, headers(http.MethodGet, "/", "x-large", strings.Repeat("x", maxHeaderBytes-3000)))
			_ = str.Close()
			ends(str)
		}},
		{"header section malformed", func(t *testing.T, qc *quic.Conn) {
			ends(openRaw(t, qc, trailerFrame("a", "b")))
		}},
		{"nothing", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, nil)
			_ = str.Close()
			ends(str)
		}},
		{"reserved frames alone", func(t *testing.T, qc *quic.Conn) {
			str := openRaw(t, qc, []byte{0x21, 5, 1, 2, 3, 4, 5, 0x21, 0})
			_ = str.Close()
			ends(str)
		}},
		{"opened out of order", func(t *testing.T, qc *quic.Conn) {
			strs := [3]*quic.Stream{}
			for i := range strs {
				strs[i], _ = qc.OpenStream()
			}
			for i := range strs {
				str := strs[len(strs)-1-i]
				if _, err := str.Write(headers(http.MethodGet, "/")); err != nil {
					t.Fatal(err)
				}
				_ = str.Close()
				ends(str)
			}
		}},
		{"unidirectional of a reserved type", func(t *testing.T, qc *quic.Conn) {
			_ = uni(t, qc, []byte{0x21, 1, 2, 3}).Close()
		}},
		{"unidirectional and reset", func(t *testing.T, qc *quic.Conn) {
			str := uni(t, qc, []byte{0x21, 1, 2, 3})
			time.Sleep(2 * latency)
			str.CancelWrite(canceled)
		}},
		{"unidirectional without a type", func(t *testing.T, qc *quic.Conn) {
			_ = uni(t, qc, nil).Close()
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/read":
						if _, err := io.Copy(io.Discard, r.Body); err != nil {
							panic(http.ErrAbortHandler)
						}
					case "/abort":
						panic(http.ErrAbortHandler)
					}
					ok(rw, r)
				})
				qc := w.raw(t)
				time.Sleep(2 * latency)
				u := w.unreadAt(qc)
				for range maxInflows + 1 {
					tt.use(t, qc)
					time.Sleep(4 * latency)
				}
				time.Sleep(time.Second)
				if memory, pieces, records := counts(u); memory != 0 || pieces != 0 || records != 0 {
					t.Errorf("%d bytes, %d pieces and %d records are left", memory, pieces, records)
				}
				if err := qc.Context().Err(); err != nil {
					t.Errorf("the connection ended: %v", err)
				}
			})
		})
	}
}

// TestRefusedStreams opens streams after GOAWAY, which quic-go refuses: none
// leaves anything in the count.
func TestRefusedStreams(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(rw http.ResponseWriter, r *http.Request) { <-w.held; ok(rw, r) })
		qc := w.raw(t)
		waiting := openRaw(t, qc, headers(http.MethodGet, "/"))
		_ = waiting.Close()
		time.Sleep(time.Second)
		u := w.unreadAt(qc)
		w.wg.Go(func() { _ = w.srv.Shutdown(t.Context()) })
		time.Sleep(time.Second)
		for range 2 * MaxStreams {
			str := openRaw(t, qc, frames(headers(http.MethodPost, "/"), data("abc")))
			if code := resetCode(t, str); code != http3.ErrCodeRequestRejected {
				t.Fatalf("a stream after GOAWAY was reset with %v", code)
			}
			time.Sleep(4 * latency)
		}
		if _, pieces, records := counts(u); pieces != 0 || records != 1 {
			t.Errorf("%d pieces and %d records are left, want those of the first request", pieces, records)
		}
		w.release()
	})
}

// TestUnacknowledgedResponse keeps the record of a request until the client
// has the whole response, as quic-go keeps the table of its stream.
func TestUnacknowledgedResponse(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			<-w.held
			ok(rw, r)
		})
		qc := w.raw(t)
		str := openRaw(t, qc, append(headers(http.MethodPost, "/"), 0, 0x80, 0x10, 0, 0)) // DATA, 1 MiB
		sendPieces(t, str, 100, 500)
		time.Sleep(time.Second)
		u := w.unreadAt(qc)
		w.lostToServer(func(simnet.Packet) bool { return true })
		w.release()
		time.Sleep(time.Second)
		if memory, pieces, records := counts(u); memory < 100*pieceEntry || memory > 110*pieceEntry || pieces != 0 || records != 1 {
			t.Errorf("before the client has the response the count is %d bytes, %d pieces and %d records, want its table", memory, pieces, records)
		}
		w.lostToServer(func(simnet.Packet) bool { return false })
		if b, err := io.ReadAll(str); err != nil || !bytes.Contains(b, []byte("ok")) {
			t.Errorf("the response is %q, %v", b, err)
		}
		time.Sleep(time.Minute)
		if memory, _, records := counts(u); memory != 0 || records != 0 {
			t.Errorf("%d bytes and %d records are left", memory, records)
		}
	})
}

// TestContentLeftBehindGap answers a request whose content has a gap. What
// came before the gap goes with the end of the request, and what waits behind
// it once the client has the response.
func TestContentLeftBehindGap(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			<-w.held
			ok(rw, r)
		})
		qc := w.raw(t)
		str := openRaw(t, qc, append(headers(http.MethodPost, "/"), 0, 0x80, 0x10, 0, 0)) // DATA, 1 MiB
		sendPieces(t, str, 50, 200)
		// The one large packet is lost, however often it is sent.
		w.lostToServer(func(p simnet.Packet) bool { return len(p.Data) > 700 })
		sendPieces(t, str, 1, 900)
		sendPieces(t, str, 30, 200)
		time.Sleep(100 * time.Millisecond)
		u := w.unreadAt(qc)
		if _, pieces, _ := counts(u); pieces < 80 {
			t.Fatalf("%d pieces wait, want 80", pieces)
		}
		w.release()
		time.Sleep(2 * latency)
		if _, pieces, _ := counts(u); pieces < 30 || pieces > 30+blockSize/200+1 {
			t.Errorf("%d pieces wait after the request, want the 30 behind the gap and those of its block", pieces)
		}
		_, _ = io.Copy(io.Discard, str)
		w.lostToServer(func(simnet.Packet) bool { return false })
		time.Sleep(time.Minute)
		if memory, pieces, records := counts(u); memory != 0 || pieces != 0 || records != 0 {
			t.Errorf("%d bytes, %d pieces and %d records are left", memory, pieces, records)
		}
	})
}

// TestHandlerOutlivesStream has handlers run on while the client cancels
// their streams and opens others: neither closes the connection.
func TestHandlerOutlivesStream(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		var gone atomic.Int32
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(io.Discard, r.Body); err == nil {
				t.Error("a canceled request has whole content")
			}
			// The frame that stops the response stands in the same packet, behind the one
			// that ended the content.
			time.Sleep(latency)
			if _, err := io.WriteString(rw, "ok"); err == nil {
				t.Error("a write on a canceled stream succeeded")
			}
			gone.Add(1)
			<-w.held
		})
		qc := w.raw(t)
		for range 2 * MaxStreams {
			str := openRaw(t, qc, frames(headers(http.MethodPost, "/"), data("abc")))
			time.Sleep(4 * latency)
			str.CancelRead(canceled)
			str.CancelWrite(canceled)
			time.Sleep(4 * latency)
		}
		time.Sleep(time.Second)
		if err := qc.Context().Err(); err != nil || gone.Load() != MaxStreams {
			t.Errorf("the connection ended with %v while %d handlers ran", err, gone.Load())
		}
		u := w.unreadAt(qc)
		w.release()
		time.Sleep(time.Second)
		if memory, _, records := counts(u); memory != 0 || records != 0 {
			t.Errorf("%d bytes and %d records are left", memory, records)
		}
	})
}

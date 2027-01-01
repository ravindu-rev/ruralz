// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// faulted is how a connection ends over a panic.
const faulted = "faulted, Unspecified error"

// faulty is the server's end of a connection, one method of which can panic.
type faulty struct {
	*end
	broken atomic.Pointer[string]
}

// breaks has method panic once, the next time that it is called. Read and Close have done their work by
// then, and the others have not begun it.
func (f *faulty) breaks(method string) { f.broken.Store(&method) }

// fault panics if method is the one that does.
func (f *faulty) fault(method string) {
	if broken := f.broken.Load(); broken != nil && *broken == method && f.broken.CompareAndSwap(broken, nil) {
		panic("in " + method)
	}
}

// Read implements net.Conn.
func (f *faulty) Read(b []byte) (int, error) {
	n, err := f.end.Read(b)
	f.fault("Read")
	return n, err
}

// Write implements net.Conn.
func (f *faulty) Write(b []byte) (int, error) {
	f.fault("Write")
	return f.end.Write(b)
}

// SetReadDeadline implements net.Conn.
func (f *faulty) SetReadDeadline(t time.Time) error {
	f.fault("SetReadDeadline")
	return f.end.SetReadDeadline(t)
}

// Close implements net.Conn.
func (f *faulty) Close() error {
	err := f.end.Close()
	f.fault("Close")
	return err
}

// again checks that nothing is left of the connection of the device: it is let in again at once.
func (d *device) again() {
	d.t.Helper()
	d.r.open(d.v).stays()
}

// TestNetworkFaults: a panic as the server reads, writes or closes an open connection ends that one alone.
// An MQTT 5.0 device is told so, unless the server was about to write to it: nothing follows a part
// of a packet.
func TestNetworkFaults(t *testing.T) {
	unspecified := []packet.Packet{disconnect(packet.UnspecifiedError, "")}
	tests := []struct {
		// in is the method that panics, and act has the server call it.
		name, in string
		act      func(r *rig, d *device)
		// hears is what a device of MQTT 5.0 gets. One of 3.1.1 gets nothing.
		hears []packet.Packet
		// before is what the server tells before the panic, with the version for %, and end how the
		// connection ended.
		before []string
		end    string
	}{
		{"between two packets", "Read", func(r *rig, d *device) {
			r.line.breaks("Read")
			d.send(&packet.Pingreq{})
		}, unspecified, nil, faulted},
		{"in a payload", "Read", func(r *rig, d *device) {
			// The memory of the message comes back too, which the rig looks at.
			b, err := message(1, "t", strings.Repeat("x", 100)).Append(nil, d.v)
			if err != nil {
				d.t.Fatal(err)
			}
			d.raw(string(b[:50]))
			synctest.Wait()
			if r.held == 0 {
				d.t.Error("no memory is held for the message")
			}
			r.line.breaks("Read")
			d.raw(string(b[50:]))
		}, unspecified, nil, faulted},
		{"in a PUBACK", "Write", func(r *rig, d *device) {
			r.line.breaks("Write")
			d.send(message(1, "t", "x"))
		}, nil, []string{"d: t x", "message %: accepted, Success"}, faulted},
		{"in a PINGRESP", "Write", func(r *rig, d *device) {
			r.line.breaks("Write")
			d.send(&packet.Pingreq{})
		}, nil, nil, faulted},
		{"as it is interrupted", "SetReadDeadline", func(r *rig, _ *device) {
			r.line.breaks("SetReadDeadline")
			r.conn.Drain(packet.AdministrativeAction)
			r.pass(5 * time.Second)
		}, nil, nil, "shutdown, Administrative action"},
		{"as it closes", "Close", func(r *rig, d *device) {
			r.line.breaks("Close")
			d.send(&packet.Disconnect{})
		}, nil, nil, "disconnected, Success"},
	}
	for _, tt := range tests {
		for _, v := range both() {
			bubble(t, tt.name+"/"+v.String(), func(_ *testing.T, r *rig) {
				d := r.open(v)
				tt.act(r, d)
				if v == v5 {
					d.left(tt.hears...)
				} else {
					d.left()
				}
				var want []string
				for _, note := range tt.before {
					want = append(want, strings.ReplaceAll(note, "%", v.String()))
				}
				r.said(append(want, "panicked: in "+tt.in, "d ends: "+tt.end, "closed "+v.String()+": "+tt.end)...)
				d.again()
			})
		}
	}
}

// TestNetworkFaultsAtTheEnds: a panic before the device was told that it is connected, or behind
// everything else, goes no further either.
func TestNetworkFaultsAtTheEnds(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		d := r.dial(v)
		synctest.Wait()
		r.line.breaks("Read")
		d.raw("\x10")
		d.left()
		r.said("panicked: in Read", "failed unknown: "+faulted)
		d.again()
	})
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		d := r.dial(v)
		r.line.breaks("Write")
		d.send(connect(v))
		// Nor does a CONNACK that refuses the device follow the one that broke off.
		d.left()
		r.said("connect d", "panicked: in Write", "d ends: "+faulted, "failed "+v.String()+": "+faulted)
		d.again()
	})
	bubble(t, "in the DISCONNECT", func(_ *testing.T, r *rig) {
		d := r.open(v5)
		r.line.breaks("Write")
		d.raw("\x00\x00")
		d.left()
		r.said("panicked: in Write", "d ends: violated, Malformed Packet", "closed 5.0: violated, Malformed Packet")
		d.again()
	})
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		d := r.open(v)
		r.conn.Drain(packet.ServerShuttingDown)
		if v == v5 {
			d.want(disconnect(packet.ServerShuttingDown, ""))
		}
		r.said("d ends: shutdown, Server shutting down", "closed "+v.String()+": shutdown, Server shutting down")
		// The server waits for the device to close its side.
		r.line.breaks("Read")
		d.raw("more")
		d.left()
		r.said("panicked: in Read")
		d.again()
	})
}

// TestHookFaults: a hook that panics ends the connection that it was told of, or lets it go on to end, and
// the hooks that follow are told all the same.
func TestHookFaults(t *testing.T) {
	refuse := func(r *rig) {
		r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer { return mqtt.Answer{Code: packet.NotAuthorized} }
	}
	tests := []struct {
		// hook is the one that panics, over what the device does once it has sent its CONNECT.
		name, hook string
		act        func(r *rig, d *device)
		hears      []packet.Packet
		want       []string
	}{
		{"Opened", "Opened", nil, []packet.Packet{disconnect(packet.UnspecifiedError, "")}, []string{
			"connect d", "opened 5.0", "panicked: in Opened", "message 5.0: dropped, Unspecified error", "d ends: " + faulted, "closed 5.0: " + faulted,
		}},
		{"Message", "Message", func(_ *rig, d *device) { d.send(message(1, "t", "x")) }, []packet.Packet{disconnect(packet.UnspecifiedError, "")}, []string{
			"connect d", "opened 5.0", "d: t x", "message 5.0: accepted, Success", "panicked: in Message",
			"message 5.0: dropped, Unspecified error", "d ends: " + faulted, "closed 5.0: " + faulted,
		}},
		{"Message, of a Will Message that is dropped", "Message", func(r *rig, _ *device) { r.conn.Drain(packet.ServerShuttingDown) }, []packet.Packet{disconnect(packet.ServerShuttingDown, "")}, []string{
			"connect d", "opened 5.0", "message 5.0: dropped, Server shutting down", "panicked: in Message",
			"d ends: shutdown, Server shutting down", "closed 5.0: shutdown, Server shutting down",
		}},
		{"Message, of a Will Message that runs", "Message", func(_ *rig, d *device) { _ = d.conn.CloseWrite() }, nil, []string{
			"connect d", "opened 5.0", "d, will: gone bye", "message 5.0: accepted, Success", "panicked: in Message",
			"d ends: lost, Unspecified error", "closed 5.0: lost, Unspecified error",
		}},
		{"Subscribe", "Subscribe", func(_ *rig, d *device) { d.send(&packet.Subscribe{ID: 1, Filters: filters("a")}) }, []packet.Packet{disconnect(packet.UnspecifiedError, "")}, []string{
			"connect d", "opened 5.0", "subscribe 5.0: Implementation specific error", "panicked: in Subscribe",
			"message 5.0: dropped, Unspecified error", "d ends: " + faulted, "closed 5.0: " + faulted,
		}},
		{"Closed", "Closed", func(_ *rig, d *device) { d.send(&packet.Disconnect{}) }, nil, []string{
			"connect d", "opened 5.0", "d ends: disconnected, Success", "closed 5.0: disconnected, Success", "panicked: in Closed",
		}},
		{"Failed", "Failed", nil, []packet.Packet{connack(packet.NotAuthorized, "")}, []string{
			"connect d", "failed 5.0: denied, Not authorized", "panicked: in Failed",
		}},
	}
	for _, tt := range tests {
		bubble(t, tt.name, func(_ *testing.T, r *rig) {
			if r.broken = tt.hook; tt.hook == "Failed" {
				refuse(r)
			}
			d := r.dial(v5)
			d.send(connect(v5, willed))
			if tt.hook != "Failed" {
				if ack, ok := d.next().(*packet.Connack); !ok || ack.Code != packet.Success {
					r.t.Errorf("the CONNECT got %s", show(ack))
				}
			}
			if tt.act != nil {
				tt.act(r, d)
			}
			d.left(tt.hears...)
			r.said(tt.want...)
			r.answer = nil
			d.again()
		})
	}
}

// TestFaultNobodyHearsOf: the connection ends over a panic too where the hook for it panics itself.
func TestFaultNobodyHearsOf(t *testing.T) {
	alone(t, func(_ *testing.T, r *rig) {
		d := r.open(v5)
		r.broken = "Panicked"
		r.line.breaks("Write")
		d.send(message(1, "t", "x"))
		d.left()
		r.said("d: t x", "message 5.0: accepted, Success", "panicked: in Write", "d ends: "+faulted, "closed 5.0: "+faulted)
		d.again()
	})
}

// clockFault is a clock that panics once it is broken, the next time that somebody looks at it.
type clockFault struct {
	*clocktest.Fake
	broken atomic.Bool
}

// Now implements clock.Clock.
func (c *clockFault) Now() time.Time {
	if c.broken.Swap(false) {
		panic("in Now")
	}
	return c.Fake.Now()
}

// TestFaultsBeside: a panic on a goroutine that is none of the connection's own, that of a time limit or that
// of the context of Serve, ends the connection too.
func TestFaultsBeside(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		clk := &clockFault{Fake: r.clk}
		r.srv = r.server(clk, nil)
		d := r.open(v)
		clk.broken.Store(true)
		// The timer of the CONNECT looks then whether there is something else to wait for.
		r.pass(10 * time.Second)
		if v == v5 {
			d.left(disconnect(packet.UnspecifiedError, ""))
		} else {
			d.left()
		}
		r.said("panicked: in Now", "d ends: "+faulted, "closed "+v.String()+": "+faulted)
		d.again()
	})
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		clk := &clockFault{Fake: r.clk}
		r.srv = r.server(clk, nil)
		d := r.open(v)
		clk.broken.Store(true)
		r.cancel()
		d.left()
		r.saidToo("panicked: in Now", "d ends: canceled, Unspecified error", "closed "+v.String()+": canceled, Unspecified error")
	})
}

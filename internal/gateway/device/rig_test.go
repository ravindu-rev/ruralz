// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/device"
	"github.com/ravindu-rev/ruralz/internal/gateway/device/devicetest"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// The versions of MQTT, and the listeners that a rig has.
const (
	v5   = packet.V5
	v311 = packet.V311

	first  = "devices"
	second = "meters"
)

// start is the time at which every test begins.
func start() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }

// digest returns a Digest that only the same text has.
func digest(of string) snapshot.Digest { return sha256.Sum256([]byte(of)) }

// keeper is the Filter of a Policy, as far as an open connection needs it: it says the same of every
// credential, Kept until a test changes that.
type keeper struct{ says atomic.Uint32 }

func (k *keeper) Keeps(*filter.Grant, time.Time) filter.Standing {
	return filter.Standing(k.says.Load()) //nolint:gosec // G115: a Standing.
}

// saying returns the Filter of another snapshot, which says s.
func saying(s filter.Standing) *keeper {
	k := new(keeper)
	k.says.Store(uint32(s))
	return k
}

// plan is what a snapshot has for devices: what each listener serves them with, nil for one that serves
// none, and the Digest of each Consumer.
type plan struct {
	on        map[string]*snapshot.ListenerMQTT
	consumers map[string]snapshot.Digest
	limits    snapshot.Limits
}

// listener changes what the listener name serves devices with. The connections that it has keep what they
// came by.
func (p *plan) listener(name string, change func(m *snapshot.ListenerMQTT)) {
	m := *p.on[name]
	change(&m)
	p.on[name] = &m
}

// gateFunc is a Gate of a test.
type gateFunc func(ctx context.Context, a *device.Applicant) device.Verdict

func (f gateFunc) SignIn(ctx context.Context, a *device.Applicant) device.Verdict { return f(ctx, a) }

// rig is a Server with what stands around it on a Node, on a fake clock. Its Gate takes every device, as
// that of the Consumer that the user name says. It lives in a bubble of testing/synctest: once that stands
// still, the Server has done all that it had to do.
type rig struct {
	t       *testing.T
	clk     *clocktest.Fake
	srv     *device.Server
	runner  *ingresstest.Runner
	budget  *body.Budget
	streams *stream.Registry
	counts  *handlertest.DeviceHandles
	metrics *emit.ListenerMetrics
	logs    lines
	// gate decides on a device.
	gate gateFunc
	// keeper is the Filter that plan has until a test puts in another.
	keeper *keeper

	// now is the current snapshot, made of plan.
	now  atomic.Pointer[snapshot.Snapshot]
	plan plan

	// serve has srv serve a connection, as serveOn has any Server do. cut ends the context of all of them,
	// and served waits for them.
	serve   func(rec device.Conn, conn net.Conn)
	serveOn func(srv *device.Server) func(device.Conn, net.Conn)
	cut     context.CancelFunc
	served  sync.WaitGroup
	// over, unless it is nil, puts a TLS session over the two ends of a connection.
	over func(near, far net.Conn) (net.Conn, net.Conn)
}

// lines keeps what is logged.
type lines struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(b)
}

// take returns what was logged since the last call.
func (l *lines) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer l.b.Reset()
	return l.b.String()
}

// Active implements device.Snapshots.
func (r *rig) Active() *snapshot.Snapshot { return r.now.Load() }

// newRig returns a rig whose Server runs until the test ends, and then has to be as it began.
func newRig(t *testing.T) *rig {
	t.Helper()
	counts, devices := handlertest.NewDevices()
	r := &rig{
		t: t, clk: clocktest.New(start()), runner: ingresstest.NewRunner(), budget: body.NewBudget(64<<20, nil),
		counts: counts, metrics: &emit.ListenerMetrics{Devices: devices}, keeper: new(keeper),
		plan: plan{on: make(map[string]*snapshot.ListenerMQTT), consumers: make(map[string]snapshot.Digest), limits: handlertest.DefaultLimits()},
	}
	for _, name := range []string{first, second} {
		r.plan.on[name] = &snapshot.ListenerMQTT{
			MaxConnections: 8, MaxKeepAlive: 20 * time.Minute, ReceiveMaximum: 4, Keeper: r.keeper, Digest: digest(name),
		}
	}
	for _, name := range []string{"sensor", "probe"} {
		r.plan.consumers[name] = digest(name)
	}
	r.publish()
	r.streams = stream.NewRegistry(r.clk, rand.NewPCG(1, 2))
	r.gate = func(_ context.Context, a *device.Applicant) device.Verdict { return r.taken(a.UserName) }
	srv, err := device.New(device.Options{
		Gate:   gateFunc(func(ctx context.Context, a *device.Applicant) device.Verdict { return r.gate(ctx, a) }),
		Runner: r.runner, Snapshots: r, Budget: r.budget, Streams: r.streams, Clock: r.clk,
		Logger: slog.New(slog.NewTextHandler(&r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	r.srv = srv
	ctx, cut := context.WithCancel(t.Context())
	looks, stop := context.WithCancel(t.Context())
	r.cut = cut
	r.serveOn = func(srv *device.Server) func(device.Conn, net.Conn) {
		return func(rec device.Conn, conn net.Conn) {
			r.served.Go(func() { srv.ServeConn(ctx, rec, conn) })
		}
	}
	r.serve = r.serveOn(srv)
	var looking sync.WaitGroup
	looking.Go(func() {
		if err := srv.Run(looks); err != nil {
			t.Errorf("Run() = %v", err)
		}
	})
	t.Cleanup(func() {
		stop()
		looking.Wait()
		cut()
		r.served.Wait()
		r.empty()
	})
	return r
}

// empty checks that nothing is left of any connection.
func (r *rig) empty() {
	r.t.Helper()
	if n := r.budget.Used(); n != 0 {
		r.t.Errorf("%d bytes of the buffer budget were not given back", n)
	}
	var open, in, out int64
	for v := range r.counts.Connections {
		open += r.counts.Connections[v].Value()
		in += r.counts.Connects[v][emit.ConnectAccepted].Value()
	}
	for _, c := range r.counts.Disconnects {
		out += c.Value()
	}
	if open != 0 || in != out {
		r.t.Errorf("the metrics say that %d devices are connected, and of %d that came %d went", open, in, out)
	}
	if n := r.clk.Pending(); n != 0 {
		r.t.Errorf("%d timers are still set", n)
	}
}

// taken is the verdict on a device that signed in as the Consumer name.
func (r *rig) taken(name string) device.Verdict {
	s := r.now.Load()
	return device.Verdict{
		Status: http.StatusOK, Consumer: s.ConsumerDigests[name], Grant: filter.Grant{Proof: name},
		Device: &ingress.Device{Identity: &filter.Identity{Method: filter.MethodAPIKey, Consumer: &expr.Consumer{Name: name}, Principal: name}},
	}
}

// make returns the snapshot of plan.
func (r *rig) make() *snapshot.Snapshot {
	r.t.Helper()
	listeners := []*snapshot.Listener{handlertest.HTTPListener("public")}
	for _, name := range slices.Sorted(maps.Keys(r.plan.on)) {
		listeners = append(listeners, &snapshot.Listener{Name: name, MQTT: r.plan.on[name]})
	}
	return handlertest.Snapshot(r.t, handlertest.Spec{Limits: r.plan.limits, Listeners: listeners, ConsumerDigests: maps.Clone(r.plan.consumers)})
}

// publish makes the snapshot of plan the current one.
func (r *rig) publish() { r.now.Store(r.make()) }

// reload changes plan, and has the Server hear that the snapshot of it became current.
func (r *rig) reload(change func(p *plan)) {
	r.t.Helper()
	change(&r.plan)
	r.publish()
	r.srv.Revised()
	synctest.Wait()
}

// dial returns a device that has a connection to a listener of the current snapshot.
func (r *rig) dial(v packet.Version, listener string) *devicetest.Device {
	r.t.Helper()
	return devicetest.New(r.t, r.plug(listener), v)
}

// plug returns the end of a device of a connection to a listener of the current snapshot.
func (r *rig) plug(listener string) net.Conn {
	rec := handlertest.NewConn(listener, "192.0.2.7:50123")
	for _, l := range r.now.Load().Listeners {
		if l.Name == listener {
			rec.MetricsV, rec.MQTTV = r.metrics, l.MQTT
		}
	}
	near, far := net.Pipe()
	if r.over != nil {
		near, far = r.over(near, far)
	}
	r.serve(rec, near)
	return far
}

// open returns a device that is signed in, as the Consumer "sensor" unless with says otherwise.
func (r *rig) open(v packet.Version, with ...func(*packet.Connect)) *devicetest.Device {
	r.t.Helper()
	d := r.dial(v, first)
	r.enter(d, with...)
	return d
}

// enter signs d in.
func (r *rig) enter(d *devicetest.Device, with ...func(*packet.Connect)) {
	r.t.Helper()
	with = append([]func(*packet.Connect){devicetest.As("sensor", "")}, with...)
	if got, want := d.SignIn(with...), "CONNACK 0x00"; got != want {
		r.t.Fatalf("the device hears %s, want %s", got, want)
	}
	synctest.Wait()
}

// hears checks what d hears next. What only MQTT 5 has, which is a DISCONNECT, one of 3.1.1 does not hear.
func (r *rig) hears(d *devicetest.Device, want ...string) {
	r.t.Helper()
	for _, w := range want {
		if d.Version() != v5 && strings.HasPrefix(w, "DISCONNECT") {
			continue
		}
		if got := d.Hears(); got != w {
			r.t.Errorf("the device hears %s, want %s", got, w)
		}
	}
}

// hold has the messages to the topic slow run until the returned function is called, for what came of them.
func (r *rig) hold() (end func(ingress.Ending)) {
	ends := make(chan ingress.Ending)
	r.runner.Answer(func(ctx context.Context, a *ingress.Arrival) ingress.Ending {
		if a.Topic != "slow" {
			return ingress.Ending{Status: http.StatusOK}
		}
		select {
		case e := <-ends:
			return e
		case <-ctx.Done():
			return ingress.Ending{}
		}
	})
	return func(e ingress.Ending) { ends <- e }
}

// topics returns the topics of the messages that ran, in order.
func (r *rig) topics() []string {
	synctest.Wait()
	var out []string
	for _, a := range r.runner.Arrivals() {
		out = append(out, a.Topic)
	}
	return out
}

// pass has the time d pass, and waits for what the Server does over it.
func (r *rig) pass(d time.Duration) {
	synctest.Wait()
	r.clk.Advance(d)
	synctest.Wait()
}

// alone runs f with a rig in a bubble of its own.
func alone(t *testing.T, f func(t *testing.T, r *rig)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) { f(t, newRig(t)) })
}

// each runs f for each version of MQTT, as a subtest of name.
func each(t *testing.T, name string, f func(t *testing.T, r *rig, v packet.Version)) {
	t.Helper()
	for _, v := range []packet.Version{v5, v311} {
		t.Run(strings.TrimPrefix(name+"/"+v.String(), "/"), func(t *testing.T) {
			alone(t, func(t *testing.T, r *rig) { f(t, r, v) })
		})
	}
}

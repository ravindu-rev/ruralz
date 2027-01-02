// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/device"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// policyOfDevices returns the one Policy of a listener for devices, which f runs.
func policyOfDevices(f handlertest.FilterFunc) *snapshot.Policy {
	return handlertest.Policy("device-key", phase.ClassAuth, v1alpha1.PolicyTypeAuthBasic, f, phase.OnRequestHeaders)
}

// meters is a Policy that takes every device as the Consumer "meters".
func meters(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
	_ = x.SetIdentity(&filter.Identity{Method: filter.MethodBasic, Consumer: &expr.Consumer{Name: "meters", Tier: "gold"}, Principal: "meters"})
	return filter.Next()
}

// devices publishes a snapshot whose listener "devices" has the Policy p, and returns a device that comes there.
func (k *kit) devices(p *snapshot.Policy, mods ...func(*handlertest.Spec)) *device.Applicant {
	k.t.Helper()
	on := &snapshot.ListenerMQTT{SignIn: *handlertest.Chain([]*snapshot.Policy{p}, nil), Digest: snapshot.Digest{1}}
	spec := handlertest.Spec{
		Listeners:       []*snapshot.Listener{handlertest.HTTPListener(handlertest.ListenerName), {Name: "devices", Protocol: v1alpha1.ListenerProtocolMQTT, Port: 1883, MQTT: on}},
		ConsumerDigests: map[string]snapshot.Digest{"meters": {2}},
	}
	for _, m := range mods {
		m(&spec)
	}
	k.publish(spec)
	conn := handlertest.NewConn("devices", "192.0.2.7:50123")
	conn.MetricsV, conn.MQTTV = k.plan.Listener("devices"), on
	return &device.Applicant{Conn: conn, UserName: "meter-7", Password: "k1"}
}

// decided checks that nothing of a sign-in is held any more, its timer included.
func (k *kit) decided() {
	k.t.Helper()
	if s := k.holder.Active(); s != nil {
		k.idle(s)
	}
	if n := k.clk.Pending(); n != 0 {
		k.t.Errorf("%d timers are set", n)
	}
}

// TestSignIn covers docs/architecture/07-multi-protocol.md "MQTT listeners", the sign-in: the Policy of the listener
// gets the CONNECT, and the verdict has all by which the device goes from then on.
func TestSignIn(t *testing.T) {
	k := newKit(t)
	var got filter.Connect
	grant := filter.Grant{Until: epoch().Add(time.Hour), Proof: "proof"}
	a := k.devices(policyOfDevices(func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		c := x.Received().Connect
		got, c.Grant = *c, grant
		if n := k.units.InUse(); n != 1 {
			t.Errorf("the Policy runs with %d in-flight units, want 1", n)
		}
		return meters(ctx, p, x)
	}))
	v := k.h.SignIn(t.Context(), a)
	if got.UserName != "meter-7" || got.Password != "k1" {
		t.Errorf("the Policy got %+v", got)
	}
	if v.Status != http.StatusOK || v.Code != "" || v.Grant != grant || v.Consumer != (snapshot.Digest{2}) {
		t.Errorf("SignIn() = %+v", v)
	}
	if id := v.Device.Identity; id == nil || id.Consumer.Name != "meters" || id.Principal != "meters" {
		t.Errorf("the device is %+v", id)
	}
	peer := netip.MustParseAddrPort("192.0.2.7:50123")
	if want := (filter.Source{IP: peer.Addr(), Port: peer.Port(), Peer: peer}); v.Device.Source != want || v.Device.TLS != nil {
		t.Errorf("the device comes from %+v with TLS %v, want %+v without", v.Device.Source, v.Device.TLS, want)
	}
	k.decided()
}

// TestSignInVariables: what CEL reads in the when of the Policy, and in accessLog.when of the record. There is no Route,
// and nothing of a request that the device did not send.
func TestSignInVariables(t *testing.T) {
	const all = `route == null && consumer == null && auth == null && request.method == "CONNECT" && request.scheme == "mqtt" && ` +
		`request.path == "" && request.host == "" && size(request.headers) == 0 && source.ip == "192.0.2.7" && source.port == 50123`
	k := newKit(t)
	p := policyOfDevices(meters)
	p.When = celtest.Program(t, celtest.At(expr.PlacePolicyWhen), all)
	a := k.devices(p, func(s *handlertest.Spec) {
		s.AccessLogWhen = celtest.Program(t, expr.Site{Place: expr.PlaceAccessLogWhen},
			`route == null && request.method == "CONNECT" && consumer.name == "meters" && auth.method == "basic" && response.status == 200 && response.code == ""`)
	})
	if v := k.h.SignIn(t.Context(), a); v.Status != http.StatusOK {
		t.Errorf("SignIn() = %+v, want that the Policy ran", v)
	}
	k.record()
}

// TestSignInRecord covers docs/architecture/10-observability.md "Access logs": a sign-in has a record as a request has,
// and is in nothing else that tells of requests.
func TestSignInRecord(t *testing.T) {
	k := newKit(t)
	a := k.devices(policyOfDevices(func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		k.clk.Advance(3 * time.Millisecond)
		return meters(ctx, p, x)
	}), func(s *handlertest.Spec) {
		s.TraceSampling = 1
		s.Routes = []handlertest.Route{{Name: "r", Forward: ok(), Listeners: []string{handlertest.ListenerName}}}
	})
	tapped := subscribe(t, k)
	k.h.SignIn(t.Context(), a)
	rec := k.record()
	if rec.TraceID == [16]byte{} || rec.SpanID == [8]byte{} || rec.Revision == "" {
		t.Errorf("the record has the trace %x, the span %x and the Revision %q", rec.TraceID, rec.SpanID, rec.Revision)
	}
	rec.TraceID, rec.SpanID, rec.Revision = [16]byte{}, [8]byte{}, ""
	if len(rec.FailureModes)+len(rec.AI) == 0 {
		rec.FailureModes, rec.AI = nil, nil
	}
	want := emit.AccessRecord{
		Start: epoch(), Listener: "devices", Protocol: "mqtt", Route: "_unmatched", Method: "CONNECT",
		Status: 200, Duration: 3 * time.Millisecond, GatewayDurationSkipped: true,
		ClientAddress: "192.0.2.7", Consumer: "meters", Tier: "gold", AuthMethod: "basic",
	}
	if !reflect.DeepEqual(rec, want) {
		t.Errorf("the record is %+v, want %+v", rec, want)
	}
	if n := len(k.tracer.Spans("server")); n != 0 {
		t.Errorf("%d server spans began", n)
	}
	l := k.plan.ListenerHandles("devices")
	if n := len(l.Requests.Events()) + len(l.Gateway.Values()) + len(l.RequestBody.Values()) + len(k.node.Responses.Codes()); n != 0 {
		t.Errorf("the metrics of requests have %d values of it", n)
	}
	// The first event of /tap is that of the request behind it.
	k.get("/")
	<-tapped.lines
	if s := tapped.String(); strings.Contains(s, "mqtt") || !strings.Contains(s, `"route":"r"`) {
		t.Errorf("/tap has %s", s)
	}
}

// TestSignInRefused: whatever keeps the Policy from signing a device in, the device does not get in. The status and the
// code are those of an HTTP client, and the record has them.
func TestSignInRefused(t *testing.T) {
	never := celtest.Program(t, celtest.At(expr.PlacePolicyWhen), `source.ip == "203.0.113.1"`)
	answers := func(r filter.Result) handlertest.FilterFunc {
		return func(context.Context, phase.Phase, filter.Exchange) filter.Result { return r }
	}
	for _, tt := range []struct {
		name   string
		f      handlertest.FilterFunc
		when   expr.Program
		status int
		code   string
	}{
		{"no credential", answers(filter.Deny(401, "RZ-AUTH-001", nil)), nil, 401, "RZ-AUTH-001"},
		{"too many attempts", answers(filter.Deny(429, "RZ-AUTH-007", nil)), nil, 429, "RZ-AUTH-007"},
		{"not authorized", answers(filter.Deny(403, "RZ-AUTH-016", nil)), nil, 403, "RZ-AUTH-016"},
		{"an answer of its own", answers(filter.Reply(&filter.Response{Status: 418})), nil, 418, ""},
		{"nobody authenticated", answers(filter.Next()), nil, 401, "RZ-AUTH-001"},
		{"when leaves the device out", meters, never, 401, "RZ-AUTH-001"},
		{"the Policy cannot decide", answers(filter.Undecided("", errors.New("no keys"))), nil, 401, "RZ-AUTH-002"},
		{"a fault", func(context.Context, phase.Phase, filter.Exchange) filter.Result { panic("a fault") }, nil, 401, "RZ-AUTH-002"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			p := policyOfDevices(tt.f)
			p.When = tt.when
			v := k.h.SignIn(t.Context(), k.devices(p))
			if want := (device.Verdict{Status: tt.status, Code: tt.code}); !reflect.DeepEqual(v, want) {
				t.Errorf("SignIn() = %+v, want %+v", v, want)
			}
			if rec := k.record(); rec.Status != tt.status || rec.Code != tt.code || rec.Consumer != "" && tt.status != 200 {
				t.Errorf("the record has %d %s of the Consumer %q", rec.Status, rec.Code, rec.Consumer)
			}
			k.decided()
		})
	}
}

// TestSignInWhenFails: a when that cannot be evaluated leaves no device out, neither of the Policy nor of the listener. An
// authentication Policy is closed, so it runs.
func TestSignInWhenFails(t *testing.T) {
	k := newKit(t)
	p := policyOfDevices(meters)
	p.When = celtest.Program(t, celtest.At(expr.PlacePolicyWhen), `request.headers["x-missing"] == "a"`)
	if v := k.h.SignIn(t.Context(), k.devices(p)); v.Status != http.StatusOK || v.Device == nil {
		t.Errorf("SignIn() = %+v, want what the Policy says", v)
	}
	want := []emit.FailureModeEntry{{Policy: "device-key", Mode: "closed"}}
	if got := k.record().FailureModes; !slices.Equal(got, want) {
		t.Errorf("the failure modes of the record are %v, want %v", got, want)
	}
}

// TestSignInTurnedAway: a Node without a free in-flight unit, and one without a snapshot, asks no Policy. As for a request,
// neither leaves a record.
func TestSignInTurnedAway(t *testing.T) {
	never := policyOfDevices(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
		t.Error("the Policy ran")
		return filter.Next()
	})
	t.Run("full", func(t *testing.T) {
		k := newKit(t, func(o *kitOptions) { o.units = 1 })
		a := k.devices(never)
		if !k.units.TryAcquire(1) {
			t.Fatal("no unit is free")
		}
		if v := k.h.SignIn(t.Context(), a); !reflect.DeepEqual(v, device.Verdict{Status: 503, Code: "RZ-RT-005"}) {
			t.Errorf("SignIn() = %+v", v)
		}
		k.units.Release(1)
		if n := len(k.alog.Records()); n != 0 {
			t.Errorf("%d records", n)
		}
		k.decided()
	})
	t.Run("no snapshot", func(t *testing.T) {
		k := newKit(t)
		a := &device.Applicant{Conn: handlertest.NewConn("devices", "192.0.2.7:50123")}
		if v := k.h.SignIn(t.Context(), a); !reflect.DeepEqual(v, device.Verdict{Status: 503, Code: "RZ-RT-016"}) {
			t.Errorf("SignIn() = %+v", v)
		}
		if n := len(k.alog.Records()); n != 0 {
			t.Errorf("%d records", n)
		}
		k.decided()
	})
}

// TestSignInTime: a Policy has 10 s to decide, in which it may wait for as long as it likes. What it says after that
// decides nothing.
func TestSignInTime(t *testing.T) {
	for name, late := range map[string]filter.Result{
		"refuses then": filter.Deny(401, "RZ-AUTH-002", nil), "lets the device in then": filter.Next(),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := newKit(t)
				a := k.devices(policyOfDevices(func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
					_ = meters(ctx, p, x)
					<-ctx.Done()
					return late
				}))
				got := make(chan device.Verdict, 1)
				go func() { got <- k.h.SignIn(t.Context(), a) }()
				synctest.Wait()
				k.clk.Advance(SignInTime - 1)
				synctest.Wait()
				select {
				case v := <-got:
					t.Errorf("SignIn() = %+v before its time was over", v)
				default:
				}
				k.clk.Advance(1)
				if v := <-got; !reflect.DeepEqual(v, device.Verdict{Status: 503, Code: "RZ-RT-011"}) {
					t.Errorf("SignIn() = %+v", v)
				}
				if rec := k.record(); rec.Status != 503 || rec.Code != "RZ-RT-011" || rec.Duration != SignInTime {
					t.Errorf("the record has %d %s after %v", rec.Status, rec.Code, rec.Duration)
				}
				k.decided()
			})
		})
	}
}

// TestSignInCutOff: a sign-in that the Node ends, at the deadline of a Drain, has the code of that. One whose connection
// ended has no status, as a request whose client is gone.
func TestSignInCutOff(t *testing.T) {
	waits := func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		_ = meters(ctx, p, x)
		<-ctx.Done()
		return filter.Undecided("", ctx.Err())
	}
	for _, tt := range []struct {
		name string
		end  func(t *testing.T, k *kit, gone context.CancelFunc)
		want device.Verdict
	}{
		{"the Drain is over", func(t *testing.T, k *kit, _ context.CancelFunc) {
			if _, err := k.holder.EndAll(t.Context(), snapshot.EndDrain); err != nil {
				t.Error(err)
			}
		}, device.Verdict{Status: 503, Code: "RZ-RT-016"}},
		{"the connection is gone", func(_ *testing.T, _ *kit, gone context.CancelFunc) { gone() }, device.Verdict{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := newKit(t)
				a := k.devices(policyOfDevices(waits))
				ctx, gone := context.WithCancel(t.Context())
				defer gone()
				got := make(chan device.Verdict, 1)
				go func() { got <- k.h.SignIn(ctx, a) }()
				synctest.Wait()
				tt.end(t, k, gone)
				if v := <-got; !reflect.DeepEqual(v, tt.want) {
					t.Errorf("SignIn() = %+v, want %+v", v, tt.want)
				}
				if rec := k.record(); rec.Status != tt.want.Status || rec.Code != tt.want.Code {
					t.Errorf("the record has %d %s", rec.Status, rec.Code)
				}
			})
		})
	}
	t.Run("the Drain was over before", func(t *testing.T) {
		k := newKit(t)
		a := k.devices(policyOfDevices(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
			t.Error("the Policy ran")
			return filter.Next()
		}))
		if _, err := k.holder.EndAll(t.Context(), snapshot.EndDrain); err != nil {
			t.Fatal(err)
		}
		if v := k.h.SignIn(t.Context(), a); !reflect.DeepEqual(v, device.Verdict{Status: 503, Code: "RZ-RT-016"}) {
			t.Errorf("SignIn() = %+v", v)
		}
	})
}

// TestSignInOnAnotherListener: a listener that a Revision took away or changed since the device connected does not sign it
// in by what it was, nor by what it is now.
func TestSignInOnAnotherListener(t *testing.T) {
	for name, to := range map[string]func(l *snapshot.Listener){
		"gone":     func(l *snapshot.Listener) { l.Name = "others" },
		"for HTTP": func(l *snapshot.Listener) { l.MQTT = nil },
		"different": func(l *snapshot.Listener) {
			l.MQTT = &snapshot.ListenerMQTT{SignIn: l.MQTT.SignIn, Digest: snapshot.Digest{9}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t)
			p := policyOfDevices(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
				t.Error("the Policy ran")
				return filter.Next()
			})
			a := k.devices(p, func(s *handlertest.Spec) {
				l := *s.Listeners[1]
				to(&l)
				s.Listeners[1] = &l
			})
			if v := k.h.SignIn(t.Context(), a); !reflect.DeepEqual(v, device.Verdict{Status: 503}) {
				t.Errorf("SignIn() = %+v, want unavailable without a code", v)
			}
			if rec := k.record(); rec.Status != 503 || rec.Code != "" {
				t.Errorf("the record has %d %s", rec.Status, rec.Code)
			}
			k.decided()
		})
	}
}

// TestSignInLogged: accessLog.when selects the record of a sign-in as it does that of a request.
func TestSignInLogged(t *testing.T) {
	for _, tt := range []struct {
		name, when string
		records    int
		errors     int64
	}{
		{"left out", `response.status >= 400`, 0, 0},
		{"selected", `request.method == "CONNECT"`, 1, 0},
		{"a runtime error", `request.headers["x-missing"] == "a"`, 1, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			a := k.devices(policyOfDevices(meters), func(s *handlertest.Spec) {
				s.AccessLogWhen = celtest.Program(t, expr.Site{Place: expr.PlaceAccessLogWhen}, tt.when)
			})
			k.h.SignIn(t.Context(), a)
			if got := len(k.alog.Records()); got != tt.records {
				t.Errorf("%d records, want %d", got, tt.records)
			}
			if got := k.node.CELErrors.Value(); got != tt.errors {
				t.Errorf("%d CEL errors, want %d", got, tt.errors)
			}
		})
	}
}

// TestSignInWithoutAnAccessLog: a Node without an access log signs devices in as well.
func TestSignInWithoutAnAccessLog(t *testing.T) {
	k := newKit(t)
	k.h.alog = nil
	if v := k.h.SignIn(t.Context(), k.devices(policyOfDevices(meters))); v.Status != http.StatusOK {
		t.Errorf("SignIn() = %+v", v)
	}
}

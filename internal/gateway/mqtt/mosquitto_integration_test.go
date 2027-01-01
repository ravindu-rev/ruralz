// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package mqtt_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// mosquitto runs mosquitto_pub as the device "d", which reads in, against a server that has around each
// connection what around puts there. It returns what that told its caller, and how the program
// ended.
func (r *rig) mosquitto(v packet.Version, around func(net.Conn) net.Conn, in string, args ...string) ([]string, error) {
	r.t.Helper()
	program, err := exec.LookPath("mosquitto_pub")
	if err != nil {
		r.t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(r.listen(around))
	if err != nil {
		r.t.Fatal(err)
	}
	args = append([]string{"-V", map[packet.Version]string{v5: "mqttv5", v311: "mqttv311"}[v], "-h", host, "-p", port, "-i", "d"}, args...)
	cmd := exec.CommandContext(r.t.Context(), program, args...) //nolint:gosec // G204: the installed client of Mosquitto, with the test's own arguments.
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.CombinedOutput()
	if len(out) > 0 {
		r.t.Logf("mosquitto_pub: %s", out)
	}
	return r.over(), err
}

// TestMosquitto: mosquitto_pub, which devices have that others made, publishes with either version,
// over connections of the system.
func TestMosquitto(t *testing.T) {
	if _, err := exec.LookPath("mosquitto_pub"); err != nil {
		t.Skip("mosquitto_pub is not installed (the package mosquitto-clients of Debian and Ubuntu has it)")
	}
	// ended returns the notes about a device that connected, did what the notes say and left.
	ended := func(v packet.Version, notes ...string) []string {
		return slices.Concat([]string{"connect d", "opened " + v.String()}, notes, []string{"d ends: disconnected, Success", "closed " + v.String() + ": disconnected, Success"})
	}
	for _, v := range both() {
		accepted := "message " + v.String() + ": accepted, Success"
		for name, tt := range map[string]struct {
			in   string
			args []string
			want []string
		}{
			"a message with QoS 0":         {"", []string{"-t", "t", "-m", "hello"}, []string{"d: t hello", accepted}},
			"a message with QoS 1":         {"", []string{"-t", "t/ö", "-m", "hello", "-q", "1"}, []string{"d: t/ö hello", accepted}},
			"no payload":                   {"", []string{"-t", "t", "-n", "-q", "1"}, []string{"d: t ", accepted}},
			"the largest payload":          {strings.Repeat("x", 1<<20), []string{"-t", "t", "-s", "-q", "1"}, []string{"d: t " + strings.Repeat("x", 1<<20), accepted}},
			"a Will Message that is taken": {"", []string{"-t", "t", "-m", "hello", "-q", "1", "--will-topic", "gone", "--will-payload", "bye", "--will-qos", "1"}, []string{"d: t hello", accepted}},
		} {
			t.Run(v.String()+"/"+name, func(t *testing.T) {
				r := newRig(t)
				got, err := r.mosquitto(v, nil, tt.in, tt.args...)
				if want := ended(v, tt.want...); err != nil || !slices.Equal(got, want) {
					t.Errorf("the server told its caller %.1000q, want %.1000q, and the program ended with %v", got, want, err)
				}
			})
		}
		t.Run(v.String()+"/more messages than may run at once", func(t *testing.T) {
			r := newRig(t)
			var in strings.Builder
			var want []string
			for i := range 100 {
				_, _ = fmt.Fprintf(&in, "line %02d\n", i)
				want = append(want, fmt.Sprintf("d: t line %02d", i))
			}
			got, err := r.mosquitto(v, nil, in.String(), "-t", "t", "-l", "-q", "1")
			if got = messages(got); err != nil || !slices.Equal(got, want) {
				t.Errorf("the Session took %q, want each message once, and the program ended with %v", got, err)
			}
		})
		t.Run(v.String()+"/a user name and a password", func(t *testing.T) {
			r := newRig(t)
			r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer {
				if c.Version != v || c.ClientID != "d" || c.UserName != "device-7" || c.Password != "secret" {
					return mqtt.Answer{Code: packet.BadUserNameOrPassword}
				}
				return mqtt.Answer{}
			}
			got, err := r.mosquitto(v, nil, "", "-t", "t", "-m", "hello", "-q", "1", "-u", "device-7", "-P", "secret")
			if want := ended(v, "d: t hello", accepted); err != nil || !slices.Equal(got, want) {
				t.Errorf("the server told its caller %q, want %q, and the program ended with %v", got, want, err)
			}
		})
		t.Run(v.String()+"/a wrong password", func(t *testing.T) {
			r := newRig(t)
			r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer {
				return mqtt.Answer{Code: packet.BadUserNameOrPassword}
			}
			got, err := r.mosquitto(v, nil, "", "-t", "t", "-m", "hello", "-q", "1", "-u", "device-7", "-P", "wrong")
			if want := []string{"connect d", "failed " + v.String() + ": denied, Bad User Name or Password"}; err == nil || !slices.Equal(got, want) {
				t.Errorf("the server told its caller %q, want %q, and the program ended with %v", got, want, err)
			}
		})
		t.Run(v.String()+"/TLS with a certificate of the device", func(t *testing.T) {
			r := newRig(t)
			at, args := certified(t)
			r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer {
				if c.TLS == nil || len(c.TLS.PeerCertificates) == 0 || c.TLS.PeerCertificates[0].Subject.CommonName != "device-7" {
					return mqtt.Answer{Code: packet.NotAuthorized}
				}
				return mqtt.Answer{}
			}
			around := func(conn net.Conn) net.Conn { return tls.Server(conn, at) }
			got, err := r.mosquitto(v, around, "", append(args, "-t", "t", "-m", "hello", "-q", "1")...)
			if want := ended(v, "d: t hello", accepted); err != nil || !slices.Equal(got, want) {
				t.Errorf("the server told its caller %q, want %q, and the program ended with %v", got, want, err)
			}
		})
	}
	t.Run("3.1.1/a message that is to be retained", func(t *testing.T) {
		r := newRig(t)
		got, err := r.mosquitto(v311, nil, "", "-t", "t", "-m", "hello", "-q", "1", "-r")
		if want := ended(v311, "d: t hello", "message 3.1.1: accepted, Success"); err != nil || !slices.Equal(got, want) {
			t.Errorf("the server told its caller %q, want %q, and the program ended with %v", got, want, err)
		}
	})
	t.Run("5.0/properties", func(t *testing.T) {
		r := newRig(t)
		r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer {
			for name, value := range c.Properties.User() {
				r.note(name + " = " + value)
			}
			return mqtt.Answer{}
		}
		r.publish = func(_ context.Context, m *mqtt.Message) mqtt.Result {
			kind, _ := m.Properties.Text(packet.ContentType)
			expiry, _ := m.Properties.Number(packet.MessageExpiryInterval)
			r.note(fmt.Sprintf("%s, %d s", kind, expiry))
			for name, value := range m.Properties.User() {
				r.note(name + ": " + value)
			}
			return mqtt.Result{}
		}
		got, err := r.mosquitto(
			v5, nil, "", "-t", "t", "-m", "{}", "-q", "1", "-D", "connect", "user-property", "plant", "7",
			"-D", "publish", "content-type", "application/json", "-D", "publish", "message-expiry-interval", "60",
			"-D", "publish", "user-property", "line", "1", "-D", "publish", "user-property", "line", "2",
		)
		want := ended(v5, "d: t {}", "application/json, 60 s", "line: 1", "line: 2", "message 5.0: accepted, Success")
		if want = slices.Insert(want, 1, "plant = 7"); err != nil || !slices.Equal(got, want) {
			t.Errorf("the server told its caller %q, want %q, and the program ended with %v", got, want, err)
		}
	})
}

// certified returns the TLS configuration of a server that asks for a certificate, and the
// arguments that have mosquitto_pub show one.
func certified(t *testing.T) (server *tls.Config, args []string) {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	device, err := ca.Client("device-7")
	if err != nil {
		t.Fatal(err)
	}
	if server, err = node.ServerTLS(ca); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trusted := filepath.Join(dir, "ca.crt")
	if err := ca.WriteFile(trusted); err != nil {
		t.Fatal(err)
	}
	certificate, key, err := device.WriteFiles(dir, "device")
	if err != nil {
		t.Fatal(err)
	}
	return server, []string{"--cafile", trusted, "--cert", certificate, "--key", key}
}

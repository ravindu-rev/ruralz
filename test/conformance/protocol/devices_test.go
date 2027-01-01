// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/device/devicetest"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// devicesDoc is the document of the MQTT listeners.
const devicesDoc = "docs/architecture/07-multi-protocol.md#mqtt-listeners"

// eventIngress is what a Node has to serve to take the connections of devices.
func eventIngress() milestone.Item {
	return milestone.Item{Milestone: 4, Track: milestone.EventIngress}
}

// The MQTT listeners of a plant, each named after what its devices sign in with, as are its Policy and
// the Consumer of its device.
const (
	byPassword    = "password"
	byToken       = "token"
	byCertificate = "certificate"
)

// refDeviceCA is the secret with the trust anchor of the certificates of devices.
const refDeviceCA = "file:/etc/ruralz/mtls/devices.pem"

// plant is a Node with MQTT listeners in front of the origin, and the devices that it knows. The topic of a
// message, plants/<case>/<behavior>, says what the origin does with its request.
type plant struct {
	*gateway
	token string
	leaf  *pki.Leaf
}

// plantOptions are what the Revisions of a plant differ in.
type plantOptions struct {
	// name is the value of the field x-revision, which each request has.
	name string
	// audience is one more audience that the Policy token accepts.
	audience string
	// tier is the tier of the Consumer password.
	tier string
	// uncertified leaves the listener certificate out.
	uncertified bool
}

// startPlant starts a Node on the first Revision of a plant.
func startPlant(t testing.TB, env ...string) *plant {
	t.Helper()
	top := newTopology(t)
	p := &plant{gateway: &gateway{top: top, origin: startOrigin(t, top), tls: top.ClientTLS(), creds: newCredentials(t, top)}}
	var err error
	if p.token, err = p.creds.idp.Mint(mockidp.RS256, map[string]any{"sub": byToken, "aud": "plant"}); err != nil {
		t.Fatal(err)
	}
	if p.leaf, err = top.CA().Client(byCertificate); err != nil {
		t.Fatal(err)
	}
	secrets := listenerSecrets(t, top)
	secrets[refDeviceCA] = top.WithCanary(top.CA().CertPEM)
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: p.bundle(plantOptions{name: "first"}), Secrets: secrets, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	p.node = nodes[0]
	return p
}

// bundle renders the Bundle of a Revision.
func (p *plant) bundle(o plantOptions) []byte {
	const certified = `
      tls:
        certificates:
          - name: main
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/main.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/main.key}}`
	var b strings.Builder
	fmt.Fprintf(&b, `apiVersion: ruralz/v1beta1
kind: Gateway
metadata: {name: plant}
spec:
  admin: {port: 9901}
  listeners:
    - name: password
      protocol: mqtt
      port: 1883
      mqtt: {authentication: password}
    - name: token
      protocol: mqtts
      port: 8883%[1]s
      mqtt: {authentication: token}
`, certified)
	if !o.uncertified {
		fmt.Fprintf(&b, `    - name: certificate
      protocol: mqtts
      port: 8884%[1]s
      mqtt: {authentication: certificate}
`, certified)
	}
	audiences := "plant"
	if o.audience != "" {
		audiences += ", " + o.audience
	}
	tier := ""
	if o.tier != "" {
		tier = "\n  tier: " + o.tier
	}
	fmt.Fprintf(&b, `---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: password}
spec:
  type: auth.basic
  config: {}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: token}
spec:
  type: auth.jwt
  config:
    issuers:
      - issuer: "%[1]s"
        jwksUrl: "%[2]s"
        audiences: [%[3]s]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: certificate}
spec:
  type: auth.mtls
  config:
    caCertificate: {secretRef: {provider: file, name: /etc/ruralz/mtls/devices.pem}}
---
apiVersion: ruralz/v1beta1
kind: Consumer
metadata: {name: password}
spec:%[4]s
  credentials:
    basic:
      - username: %[5]s
        hash: "%[6]s"
---
apiVersion: ruralz/v1beta1
kind: Consumer
metadata: {name: token}
spec:
  credentials:
    jwt:
      - issuer: "%[1]s"
        subject: token
---
apiVersion: ruralz/v1beta1
kind: Consumer
metadata: {name: certificate}
spec:
  credentials:
    certificates:
      - name: main
        subject: "%[7]s"
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: case}
spec:
  type: headers
  config:
    request:
      set:
        - {name: %[8]s, valueExpression: request.pathParams.case}
        - {name: x-consumer, valueExpression: consumer.name}
        - {name: x-revision, value: %[9]s}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: origin}
spec:
  protocol: http
  connectTimeout: %[10]s
  endpoints:
    - address: "%[11]s"
  retries:
    attempts: 0
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: plants}
spec:
  match: {topic: "plants/{case}/{behavior}"}
  timeout: %[12]s
  policies: [{name: case}]
  upstreams: [{name: origin}]
`, p.creds.idp.Issuer(), p.creds.idp.JWKSURL(), audiences, tier, p.creds.basicUser, p.creds.basicHash, p.leaf.Cert.Subject,
		strings.ToLower(caseHeader), o.name, originConnectTimeout, p.origin.addr(upH1), drainRouteTimeout)
	return []byte(b.String())
}

// versions are the versions of MQTT that a Node speaks.
func versions() []packet.Version { return []packet.Version{packet.V311, packet.V5} }

// dial opens a connection to the listener at of the Node, with the certificate of the device on certificate.
func (p *plant) dial(t testing.TB, at string) net.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), dialTimeout)
	defer cancel()
	nd := &net.Dialer{}
	var conn net.Conn
	var err error
	if at == byPassword {
		conn, err = nd.DialContext(ctx, "tcp", p.node.Addr(at))
	} else {
		cfg := p.tls.Clone()
		if at == byCertificate {
			cert, cerr := p.leaf.TLSCertificate()
			if cerr != nil {
				t.Fatal(cerr)
			}
			cfg.Certificates = []tls.Certificate{cert}
		}
		conn, err = (&tls.Dialer{NetDialer: nd, Config: cfg}).DialContext(ctx, "tcp", p.node.Addr(at))
	}
	if err != nil {
		t.Fatalf("no connection to the listener %s: %v", at, err)
	}
	return conn
}

// credential is what the device of the listener at signs in with.
func (p *plant) credential(at string) func(*packet.Connect) {
	switch at {
	case byPassword:
		return devicetest.As(p.creds.basicUser, p.creds.basicPassword)
	case byToken:
		return devicetest.As("any", p.token)
	default:
		return func(*packet.Connect) {}
	}
}

// signIn has a device sign in on the listener at, under the Client Identifier id.
func (p *plant) signIn(t testing.TB, at, id string, v packet.Version) *devicetest.Device {
	t.Helper()
	d := devicetest.New(t, p.dial(t, at), v)
	if got, want := d.SignIn(devicetest.Named(id), p.credential(at)), "CONNACK 0x00"; got != want {
		t.Fatalf("a device of %s on the listener %s hears %s, want %s", v, at, got, want)
	}
	return d
}

// wantMessage checks the one request that the origin got of case id: the message payload of the device at the
// listener at, on the Revision named revision.
func (p *plant) wantMessage(t testing.TB, id, behavior, at, payload, revision string) {
	t.Helper()
	r := p.origin.only(t, id)
	if want := "/plants/" + id + "/" + behavior; r.Method != http.MethodPost || r.RequestURI != want || string(r.Body) != payload {
		t.Errorf("the origin got %s %s %q, want POST %s %q", r.Method, r.RequestURI, r.Body, want, payload)
	}
	if got := r.Header.Get("X-Consumer"); got != at {
		t.Errorf("the message is of the Consumer %q, want %q", got, at)
	}
	if got := r.Header.Get("X-Revision"); got != revision {
		t.Errorf("the message ran on the Revision %q, want %q", got, revision)
	}
}

// mosquitto is the program mosquitto_pub, a device that others made.
type mosquitto struct {
	path, ca, certificate, key string
}

// mosquittoOf returns the program with the files of the device of p, and skips t where it is not installed.
func mosquittoOf(t testing.TB, p *plant) *mosquitto {
	t.Helper()
	m := &mosquitto{}
	var err error
	if m.path, err = exec.LookPath("mosquitto_pub"); err != nil {
		t.Skip("mosquitto_pub is not installed (the package mosquitto-clients of Debian and Ubuntu has it)")
	}
	dir := t.TempDir()
	m.ca = filepath.Join(dir, "ca.pem")
	if err := p.top.CA().WriteFile(m.ca); err != nil {
		t.Fatal(err)
	}
	if m.certificate, m.key, err = p.leaf.WriteFiles(dir, "device"); err != nil {
		t.Fatal(err)
	}
	return m
}

// command returns the program with what it needs to sign in on the listener at of p, and args.
func (m *mosquitto) command(ctx context.Context, t testing.TB, p *plant, at string, v packet.Version, args ...string) *exec.Cmd {
	t.Helper()
	host, port, err := net.SplitHostPort(p.node.Addr(at))
	if err != nil {
		t.Fatal(err)
	}
	all := []string{"--protocol-version", "5", "--host", host, "--port", port}
	if v == packet.V311 {
		all[1] = "311"
	}
	if at != byPassword {
		all = append(all, "--cafile", m.ca)
	}
	switch at {
	case byPassword:
		all = append(all, "--username", p.creds.basicUser, "--pw", p.creds.basicPassword)
	case byToken:
		all = append(all, "--username", "any", "--pw", p.token)
	case byCertificate:
		all = append(all, "--cert", m.certificate, "--key", m.key)
	}
	return exec.CommandContext(ctx, m.path, append(all, args...)...) //nolint:gosec // G204: the installed client of Mosquitto, with the test's own arguments.
}

// run runs the program to its end and returns what it prints and its exit code.
func (m *mosquitto) run(t testing.TB, p *plant, at string, v packet.Version, args ...string) (out string, code int) {
	t.Helper()
	b, err := m.command(guard(t, exchangeGuard), t, p, at, v, args...).CombinedOutput()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return string(b), exit.ExitCode()
	}
	if err != nil {
		t.Fatalf("mosquitto_pub: %v: %s", err, b)
	}
	return string(b), 0
}

// TestMosquittoPublishes: a device with mosquitto_pub publishes to an HTTP Upstream, in either version, and
// signs in with a password, a token or a certificate.
func TestMosquittoPublishes(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, eventIngress())
	t.Logf("rule: %s", devicesDoc)
	p := startPlant(t)
	m := mosquittoOf(t, p)
	const payload = `{"celsius": 21.5}`
	for _, v := range versions() {
		for _, at := range []string{byPassword, byToken, byCertificate} {
			t.Run(v.String()+"/"+at, func(t *testing.T) {
				id := p.origin.newCase()
				out, code := m.run(t, p, at, v, "--qos", "1", "--topic", "plants/"+id+"/"+bOK, "--message", payload)
				if out != "" || code != 0 {
					t.Errorf("mosquitto_pub ends with %d and says %q, want 0 without a word", code, out)
				}
				p.wantMessage(t, id, bOK, at, payload, "first")
			})
		}
		t.Run(v.String()+"/a wrong password", func(t *testing.T) {
			id := p.origin.newCase()
			out, code := m.run(t, p, byPassword, v, "--pw", "wrong", "--qos", "1", "--topic", "plants/"+id+"/"+bOK, "--message", payload)
			// The program ends with the code of the CONNACK.
			want := int(packet.BadUserNameOrPassword)
			if v == packet.V311 {
				want = 4
			}
			if n := len(p.origin.requests(id)); code != want || n != 0 {
				t.Errorf("mosquitto_pub ends with %d and says %q, and the origin has %d requests, want %d and none", code, out, n, want)
			}
		})
		t.Run(v.String()+"/a message that fails", func(t *testing.T) {
			id := p.origin.newCase()
			out, code := m.run(t, p, byPassword, v, "--qos", "1", "--topic", "plants/"+id+"/"+bFlaky, "--message", payload)
			p.wantMessage(t, id, bFlaky, byPassword, payload, "first")
			// MQTT 5 has a word for it, which the program passes on. With 3.1.1 it loses the connection.
			if v == packet.V5 && !strings.Contains(out, "Unspecified error") || v == packet.V311 && code == 0 {
				t.Errorf("mosquitto_pub ends with %d and says %q", code, out)
			}
		})
		t.Run(v.String()+"/a Will Message", func(t *testing.T) {
			ctx := guard(t, exchangeGuard)
			said, gone := p.origin.newCase(), p.origin.newCase()
			cmd := m.command(ctx, t, p, byPassword, v, "--qos", "1", "--topic", "plants/"+said+"/"+bOK, "--stdin-line",
				"--will-qos", "1", "--will-topic", "plants/"+gone+"/"+bOK, "--will-payload", "gone")
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(in, payload+"\n"); err != nil {
				t.Fatal(err)
			}
			if _, err := p.origin.waitRequests(ctx, said, 1); err != nil {
				t.Fatal(err)
			}
			p.wantMessage(t, said, bOK, byPassword, payload, "first")
			if n := len(p.origin.requests(gone)); n != 0 {
				t.Errorf("the Will Message of a device that is there ran %d times", n)
			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = cmd.Wait()
			if _, err := p.origin.waitRequests(ctx, gone, 1); err != nil {
				t.Errorf("no Will Message: %v; mosquitto_pub says %q", err, out.String())
				return
			}
			p.wantMessage(t, gone, bOK, byPassword, "gone", "first")
		})
	}
}

// ends returns what a device hears as the Node ends its connection with code, without a word before: MQTT 3.1.1
// has no DISCONNECT for a server.
func ends(d *devicetest.Device, code packet.ReasonCode) (got, want []string) {
	if d.Version() == packet.V5 {
		return []string{d.Hears(), d.Hears()}, []string{fmt.Sprintf("DISCONNECT 0x%02X", uint8(code)), devicetest.Closed}
	}
	return []string{d.Hears()}, []string{devicetest.Closed}
}

// wantEnd checks that the Node ends the connection of the device name with code.
func wantEnd(t testing.TB, name string, d *devicetest.Device, code packet.ReasonCode) {
	t.Helper()
	if got, want := ends(d, code); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the device %s hears %q, want %q", name, got, want)
	}
}

// TestDevicesReload: a Hot Reload ends no connection of a device but those whose sign-in does not stand by the
// new Revision, and those at once, while their devices are silent.
func TestDevicesReload(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, eventIngress())
	t.Logf("rule: %s", devicesDoc)
	p := startPlant(t)
	open := map[string]map[string]*devicetest.Device{}
	for _, at := range []string{byPassword, byToken, byCertificate} {
		open[at] = map[string]*devicetest.Device{}
		for _, v := range versions() {
			open[at][v.String()] = p.signIn(t, at, v.String(), v)
		}
	}
	o := plantOptions{name: "first"}
	for _, step := range []struct {
		name   string
		change func()
		// ends are the devices that have to go.
		ends string
	}{
		{name: "a change of a Route", change: func() {}},
		{name: "the Policy of a listener", change: func() { o.audience = "other" }, ends: byToken},
		{name: "a Consumer", change: func() { o.tier = "gold" }, ends: byPassword},
		{name: "a listener less", change: func() { o.uncertified = true }, ends: byCertificate},
	} {
		if !t.Run(step.name, func(t *testing.T) {
			step.change()
			o.name = strings.ReplaceAll(step.name, " ", "-")
			p.reload(t, p.bundle(o))
			for v, d := range open[step.ends] {
				wantEnd(t, step.ends+" of "+v, d, packet.AdministrativeAction)
			}
			delete(open, step.ends)
			for at, ds := range open {
				for v, d := range ds {
					id := p.origin.newCase()
					d.Publish(1, "plants/"+id+"/"+bOK, v)
					if got, want := d.Hears(), "PUBACK 1 0x00"; got != want {
						t.Errorf("the device %s of %s hears %s, want %s", at, v, got, want)
						continue
					}
					p.wantMessage(t, id, bOK, at, v, o.name)
				}
			}
			if step.ends == "" || step.ends == byCertificate {
				return
			}
			p.signIn(t, step.ends, "again", packet.V5)
		}) {
			t.Fatalf("%s failed, and the next step builds on it", step.name)
		}
	}
	if conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", p.node.Addr(byCertificate)); err == nil {
		_ = conn.Close()
		t.Error("the port of the listener that is no more is open")
	}
}

// signedIn matches the access record of a sign-in.
func signedIn(id string) *regexp.Regexp {
	return regexp.MustCompile(`"msg":"access".*"listener":"` + id + `".*"method":"CONNECT"`)
}

// TestDevicesHandover: in a Zero-Downtime Upgrade a device stays with the old process until that drains, which
// lets its messages come to their end, and the next connection goes to the successor.
func TestDevicesHandover(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	node.NeedServed(t, eventIngress())
	t.Logf("rule: %s", handoverDoc)
	p := startPlant(t)
	ctx := guard(t, holdWait)
	old := p.node.Process()
	before, held := map[string]*devicetest.Device{}, map[string]string{}
	for _, v := range versions() {
		d, id := p.signIn(t, byToken, v.String(), v), p.origin.newCase()
		before[v.String()], held[v.String()] = d, id
		d.Publish(7, "plants/"+id+"/"+bHold, "")
		if err := p.origin.waitHeld(ctx, id, 1); err != nil {
			t.Fatal(err)
		}
	}
	successor, err := p.node.Handover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := advancing(ctx, p.top, func() error { return p.node.WaitHolder(ctx, successor) }); err != nil {
		t.Fatalf("the successor did not take over: %v", err)
	}
	after := p.signIn(t, byPassword, "after", packet.V5)
	if _, err := successor.WaitOutput(ctx, signedIn(byPassword)); err != nil {
		t.Errorf("the successor did not sign the device in: %v", err)
	}
	for v, id := range maps.All(held) {
		p.origin.releaseCase(id)
		if got, want := before[v].Hears(), "PUBACK 7 0x00"; got != want {
			t.Errorf("the device of %s hears %s from the old process, want %s", v, got, want)
		}
	}
	p.throughWindow(ctx, func() {
		for v, d := range before {
			wantEnd(t, v, d, packet.ServerShuttingDown)
		}
	})
	if err := p.top.Advance(ctx, drain.JitterWindow); err != nil {
		t.Fatal(err)
	}
	if err := advancing(ctx, p.top, func() error {
		code, err := old.Wait(ctx)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit code %d", code)
		}
		return err
	}); err != nil {
		t.Fatalf("the old process did not end its Drain with 0: %v", err)
	}
	after.Goes()
}

// throughWindow runs wait while the clock walks through the jitter window of a Drain, in which wait hears how the
// devices are told that the Node goes. One jump over the window would pass the moment at which a device is told
// together with the time that it has for its goodbye, which begins there, so the Node would cut the connection before
// it could write the DISCONNECT.
func (p *plant) throughWindow(ctx context.Context, wait func()) {
	_ = advancing(ctx, p.top, func() error { wait(); return nil })
}

// TestDevicesDrain: from stop-accepting on no device signs in. The others hear within the jitter window that the
// Node goes, those with a message at work once that has its answer, which the Drain deadline gives at the latest.
func TestDevicesDrain(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	node.NeedServed(t, eventIngress())
	t.Logf("rule: %s", drainDoc)
	p := startPlant(t, setting.EnvLogLevel+"=debug")
	ctx := guard(t, deadlineWait)
	type pair struct {
		v                       packet.Version
		idle, busy, stuck, late *devicetest.Device
		answers, never          string
	}
	var pairs []*pair
	for _, v := range versions() {
		c := &pair{v: v, answers: p.origin.newCase(), never: p.origin.newCase()}
		c.idle, c.busy, c.stuck = p.signIn(t, byPassword, v.String(), v), p.signIn(t, byToken, v.String(), v), p.signIn(t, byCertificate, v.String(), v)
		c.busy.Publish(1, "plants/"+c.answers+"/"+bHold, "")
		c.stuck.Publish(2, "plants/"+c.never+"/"+bHold, "")
		for _, id := range []string{c.answers, c.never} {
			if err := p.origin.waitHeld(ctx, id, 1); err != nil {
				t.Fatal(err)
			}
		}
		pairs = append(pairs, c)
	}
	if err := p.node.Signal(ctx, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitDraining(ctx, t, p.node)
	deadline := p.top.Now().Add(drain.AcceptWindow + drain.Deadline)
	for _, c := range pairs {
		c.idle.Goes()
		c.late = devicetest.New(t, p.dial(t, byPassword), c.v)
	}
	if err := p.top.Advance(ctx, drain.AcceptWindow); err != nil {
		t.Fatal(err)
	}
	if _, err := p.node.Process().WaitOutput(ctx, regexp.MustCompile(`"msg":"drain stopped accepting"`)); err != nil {
		t.Fatal(err)
	}
	// The first wave of the shards comes after the Drain told the devices, so nobody signs in from there on.
	if err := p.top.Advance(ctx, drain.JitterWindow/drain.Waves); err != nil {
		t.Fatal(err)
	}
	if _, err := p.node.Process().WaitOutput(ctx, regexp.MustCompile(`"msg":"drain shut down a server shard"`)); err != nil {
		t.Fatal(err)
	}
	for _, c := range pairs {
		want := "CONNACK 0x88 RZ-RT-016"
		if c.v == packet.V311 {
			want = "CONNACK 0x03"
		}
		if got := c.late.SignIn(devicetest.Named("late"), p.credential(byPassword)); got != want {
			t.Errorf("a device of %s that signs in during the Drain hears %s, want %s", c.v, got, want)
		}
	}
	p.throughWindow(ctx, func() {
		for _, c := range pairs {
			wantEnd(t, "idle of "+c.v.String(), c.idle, packet.ServerShuttingDown)
			p.origin.releaseCase(c.answers)
			if got, want := c.busy.Hears(), "PUBACK 1 0x00"; got != want {
				t.Errorf("a device of %s with a message at work hears %s, want %s", c.v, got, want)
			}
			wantEnd(t, "busy of "+c.v.String(), c.busy, packet.ServerShuttingDown)
		}
	})
	if err := p.top.Advance(ctx, deadline.Sub(p.top.Now())); err != nil {
		t.Fatal(err)
	}
	for _, c := range pairs {
		if c.v == packet.V5 {
			if got, want := c.stuck.Hears(), "PUBACK 2 0x80 RZ-RT-016"; got != want {
				t.Errorf("a device whose message has no answer by the deadline hears %s, want %s", got, want)
			}
		}
		wantEnd(t, "stuck of "+c.v.String(), c.stuck, packet.ServerShuttingDown)
	}
	code, err := p.node.Stop(guard(t, deadlineWait))
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Errorf("the Node exited %d after the Drain, want 0", code)
	}
}

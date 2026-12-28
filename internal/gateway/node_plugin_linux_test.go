// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/artifact"
	"github.com/ravindu-rev/ruralz/internal/gateway/handover"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	pluginv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/plugin/v1"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// denyGuest is a Plugin that answers every request 403 "denied" in
// onRequestHeaders.
func denyGuest() []byte {
	g := ht.NewGuest("response_send")
	g.Phase("rz_on_request_headers", nil, ht.Check(g.Call("response_send", ht.I32Const(403), g.Str("denied")), 0), ht.I32Const(1))
	return g.Encode()
}

// What holdGuest logs.
const (
	instanceMade = "holdGuest: instance made"
	callHeld     = "holdGuest: call held"
)

// holdGuest is a Plugin that lets every request on, but holds a call and its
// instance until the Node's clock moves. It logs instanceMade when a pool
// makes an instance, and callHeld once a move of the clock ends the call.
func holdGuest() []byte {
	const count, start = 0, 1 // The locals.
	info := ht.I32Const(int32(pluginv1.Level_LEVEL_INFO))
	g := ht.NewGuest("clock_now", "log")
	now := ht.Code(ht.Check(g.Call("clock_now", ht.Addr(ht.Scratch)), 0), ht.Addr(ht.Scratch), ht.I64Load(0))
	g.Configure(ht.Check(g.Call("log", info, g.Str(instanceMade)), 0), ht.I32Const(0))
	g.Phase("rz_on_request_headers", []ht.Locals{{N: 1, Type: ht.I32}, {N: 1, Type: ht.I64}},
		now, ht.LocalSet(start),
		ht.Check(g.Call("log", info, g.Str(callHeld)), 0),
		ht.Loop(ht.BlockEmpty),
		// A call may look at the clock 1,000 times. The count between two
		// looks takes tens of milliseconds, so they last longer than any
		// wait of these tests.
		ht.I32Const(1_500_000), ht.LocalSet(count),
		ht.Loop(ht.BlockEmpty),
		ht.LocalGet(count), ht.I32Const(1), ht.Op(ht.OpI32Sub), ht.LocalTee(count), ht.BrIf(0),
		ht.End(),
		now, ht.LocalGet(start), ht.Op(ht.OpI64Eq), ht.BrIf(0),
		ht.End(),
		ht.I32Const(0))
	return g.Encode()
}

// spinGuest is a Plugin whose onRequestHeaders never returns, so a call holds
// its instance until limits.timeout.
func spinGuest() []byte {
	g := ht.NewGuest()
	g.Phase("rz_on_request_headers", nil, ht.Loop(ht.BlockEmpty), ht.Br(0), ht.End(), ht.I32Const(0))
	return g.Encode()
}

// pushPlugin pushes guest, signed by signer, to a registry of its own and
// returns the registry and the image's reference.
func pushPlugin(t *testing.T, guest []byte, signer *signingtest.Key) (*ociregistry.Server, string) {
	t.Helper()
	s := ociregistry.Start(t, ociregistry.Options{})
	repo, err := signing.NewRepository(signing.Reference{Registry: s.Host(), Repository: "acme/plugins"}, signing.RegistryOptions{RootCAs: s.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	md := pluginartifact.Push(t.Context(), t, repo, guest, pluginartifact.Options{Sign: signer})
	return s, s.Host() + "/acme/plugins:1.0.0@" + md.Digest.String()
}

// pluginEnv returns the settings of a Node on f whose trust policy trusts
// key for Plugins.
func pluginEnv(t *testing.T, f fixture, key *signingtest.Key) map[string]string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "plugins.pem"), string(key.PublicKeyPEM(t)))
	trust := filepath.Join(dir, "trust.yaml")
	writeFile(t, trust, "plugins:\n  keys: [plugins.pem]\n")
	return f.env(map[string]string{setting.EnvTrustPolicyFile: trust})
}

// pluginBundle is a Bundle with a Route that runs the Plugin of image through
// plugin Policies.
type pluginBundle struct {
	image string
	// limits are the Plugin's and nodeCap the Gateway's
	// limits.maxPluginMemoryBytes, "" for the defaults.
	limits, nodeCap string
	// capabilities are what the Plugin may use, "" for response.send.
	capabilities string
	// policies is how many Policies run the Plugin, each with a config of its
	// own, which gives it a pool of its own.
	policies int
}

// write writes b as f's Bundle.
func (b pluginBundle) write(t *testing.T, f fixture) {
	t.Helper()
	limits, nodeCap := "", ""
	if b.limits != "" {
		limits = "\n  limits: " + b.limits
	}
	if b.nodeCap != "" {
		nodeCap = "\n  limits: {maxPluginMemoryBytes: " + b.nodeCap + "}"
	}
	var policies, attached strings.Builder
	for i := range b.policies {
		name := "plugin-" + strconv.Itoa(i)
		policies.WriteString("---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata:\n  name: " + name +
			"\nspec:\n  type: plugin\n  plugin: guest\n  filterClass: authz\n  failureMode: closed\n  config: {pool: " + name + "}\n")
		attached.WriteString("    - name: " + name + "\n")
	}
	writeFile(t, f.bundle, "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: "+strconv.Itoa(f.adminPort)+nodeCap+
		"\n  listeners:\n    - name: web\n      protocol: http\n      port: "+strconv.Itoa(f.webPort)+"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: http\n  endpoints:\n    - address: \""+f.upstream+"\"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Plugin\nmetadata:\n  name: guest\nspec:\n  image: "+b.image+
		"\n  abi: ruralz.plugin.v1\n  phases: [onRequestHeaders]\n  capabilities: ["+cmp.Or(b.capabilities, "response.send")+"]"+limits+"\n"+
		policies.String()+
		"---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: orders\nspec:\n  match:\n    path:\n      prefix: /\n  upstreams:\n    - name: orders\n  policies:\n"+attached.String())
}

// writePluginBundle writes f's Bundle with a Route that runs the Plugin of
// image through a plugin Policy.
func writePluginBundle(t *testing.T, f fixture, image string) {
	t.Helper()
	pluginBundle{image: image, policies: 1}.write(t, f)
}

// TestRunServesSignedPlugin runs a file-mode Node whose Route runs a
// Plugin (docs/architecture/05-wasm-plugin-system.md "Hot-swap
// lifecycle"): the Node fetches the artifact by digest from the registry
// the image names, through the egress guard and RURALZ_FETCH_ALLOW,
// verifies its signature under the trust policy's plugins policy, caches
// it under the data directory and serves the guest's answer; a Node whose
// trust policy does not hold the signer refuses the Revision with
// RZ-CFG-033 and never turns ready.
func TestRunServesSignedPlugin(t *testing.T) {
	up := upstreamServer(t)
	signer := signingtest.NewKey(t)
	s, image := pushPlugin(t, denyGuest(), signer)

	for _, tt := range []struct {
		name    string
		trusted *signingtest.Key
	}{
		{name: "signed by a trusted key", trusted: signer},
		{name: "signed by another key", trusted: signingtest.NewKey(t)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, up.Listener.Addr().String())
			writePluginBundle(t, f, image)
			env := pluginEnv(t, f, tt.trusted)

			n := &testNode{t: t, clk: clocktest.New(epoch()), logs: &syncBuffer{}, stderr: &syncBuffer{}, exited: make(chan struct{})}
			ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
			n.cancel = cancel
			p := testProcess(n.clk, env)
			p.roots = s.RootCAs()
			go func() {
				defer close(n.exited)
				n.code = run(ctx, nil, n.logs, n.stderr, p)
			}()
			t.Cleanup(func() {
				n.stop()
				if t.Failed() {
					t.Logf("Node log:\n%s", n.logs.String())
				}
			})
			adminURL := "http://127.0.0.1:" + strconv.Itoa(f.adminPort)
			webURL := "http://127.0.0.1:" + strconv.Itoa(f.webPort)

			if tt.trusted != signer {
				n.still("the refusal logged", func() bool { return strings.Contains(n.logs.String(), "RZ-CFG-033") })
				if code, _, _ := get(t.Context(), adminURL+admin.PathReadyz, false); code == http.StatusOK {
					t.Fatal("a Node turned ready on a Plugin its trust policy does not trust")
				}
				return
			}
			n.still("the Revision activated", func() bool { return strings.Contains(n.logs.String(), `"msg":"revision activated"`) })
			n.eventually("/readyz ready on the Plugin", func() bool {
				code, _, _ := get(t.Context(), adminURL+admin.PathReadyz, false)
				return code == http.StatusOK
			})
			if code, _, body := get(t.Context(), webURL+"/c", false); code != http.StatusForbidden || body != "denied" {
				t.Fatalf("GET /c = %d %q, want the Plugin's 403 denied", code, body)
			}
			cache, err := os.ReadDir(filepath.Join(f.data, filepath.FromSlash(artifact.CacheDir), "sha256"))
			if err != nil || len(cache) == 0 {
				t.Fatalf("artifact cache = %v, %v; want the Plugin cached", cache, err)
			}
			if code := n.stop(); code != ExitOK {
				t.Fatalf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
			}
		})
	}
}

// TestRunRefusedRegistry covers a Node whose RURALZ_FETCH_ALLOW lacks the
// address of the registry that an artifact of its Bundle names
// (docs/architecture/05-wasm-plugin-system.md "OCI artifact"): it refuses the
// Revision once, with the code of that artifact, and neither asks the registry
// nor tries again, however long it waits. Started with settings that admit the
// address, it serves the Revision.
func TestRunRefusedRegistry(t *testing.T) {
	up := upstreamServer(t)
	signer := signingtest.NewKey(t)
	for _, tt := range []struct {
		name, code string
		write      func(t *testing.T, f fixture) *ociregistry.Server
	}{
		{"of a Plugin", "RZ-CFG-028", func(t *testing.T, f fixture) *ociregistry.Server {
			s, image := pushPlugin(t, denyGuest(), signer)
			writePluginBundle(t, f, image)
			return s
		}},
		{"of a policy artifact", "RZ-CFG-054", func(t *testing.T, f fixture) *ociregistry.Server {
			s := ociregistry.Start(t, ociregistry.Options{})
			writePolicyBundle(t, f, pushPolicy(t, s, signer, hub.MediaTypeRego, "package ruralz\n\nallow := true\n"))
			return s
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, up.Listener.Addr().String())
			s := tt.write(t, f)
			env := pluginEnv(t, f, signer)
			env[setting.EnvFetchAllow] = "192.0.2.0/24"
			before := len(s.Requests())
			roots := func(p *process) { p.roots = s.RootCAs() }
			n := startNode(t, env, roots)
			n.still("the refusal logged", func() bool { return strings.Contains(n.logs.String(), `"msg":"revision rejected"`) })
			// Ten minutes, far more than the longest wait before a retry.
			for range 60 {
				n.clk.Advance(10 * time.Second)
				time.Sleep(5 * time.Millisecond)
			}
			logs := n.logs.String()
			if !strings.Contains(logs, tt.code) || strings.Contains(logs, "retry_in") || strings.Contains(logs, "revision retry rejected") {
				t.Errorf("the Node did not refuse the Revision once with %s:\n%s", tt.code, logs)
			}
			if asked := len(s.Requests()) - before; asked != 0 {
				t.Errorf("the refused registry got %d requests", asked)
			}
			n.stop()

			env[setting.EnvFetchAllow] = "127.0.0.0/8"
			n = startNode(t, env, roots)
			n.still("the Revision activated", func() bool { return strings.Contains(n.logs.String(), `"msg":"revision activated"`) })
		})
	}
}

// TestRunHoldsLastKnownGoodBack covers a Revision whose artifact the cache on
// disk cannot take (docs/architecture/03-data-plane.md "Activation"): the Node
// serves it, but Last-Known-Good stays the Revision before it, which a restart
// boots. Once the cache takes the artifact, the Revision becomes
// Last-Known-Good, and a restart boots it while the registry is down.
func TestRunHoldsLastKnownGoodBack(t *testing.T) {
	up := upstreamServer(t)
	signer := signingtest.NewKey(t)
	for _, tt := range []struct {
		name string
		// push pushes an artifact with which a Route refuses every request, and
		// returns its registry and what writes the Bundle that names it.
		push func(t *testing.T) (*ociregistry.Server, func(t *testing.T, f fixture))
	}{
		{"of a Plugin", func(t *testing.T) (*ociregistry.Server, func(*testing.T, fixture)) {
			s, image := pushPlugin(t, denyGuest(), signer)
			return s, func(t *testing.T, f fixture) { writePluginBundle(t, f, image) }
		}},
		{"of a policy artifact", func(t *testing.T) (*ociregistry.Server, func(*testing.T, fixture)) {
			s := ociregistry.Start(t, ociregistry.Options{})
			ref := pushPolicy(t, s, signer, hub.MediaTypeRego, "package ruralz\n\nallow := false\n")
			return s, func(t *testing.T, f fixture) { writePolicyBundle(t, f, ref) }
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, write := tt.push(t)
			var down atomic.Bool
			s.Intercept(func(w http.ResponseWriter, _ *http.Request) bool {
				if down.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
				return down.Load()
			})
			f := newFixture(t, up.Listener.Addr().String())
			env := pluginEnv(t, f, signer)
			unparsable := func() { writeFile(t, f.bundle, "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata: [unclosed\n") }
			// serving starts a Node and waits until its Route answers want.
			serving := func(want int) *testNode {
				t.Helper()
				n := startNode(t, env, func(p *process) { p.roots = s.RootCAs() })
				n.still("a Revision active", func() bool {
					code, _, _ := get(t.Context(), "http://127.0.0.1:"+strconv.Itoa(f.adminPort)+admin.PathReadyz, false)
					return code == http.StatusOK
				})
				if code, _, body := get(t.Context(), "http://127.0.0.1:"+strconv.Itoa(f.webPort)+"/c", false); code != want {
					t.Fatalf("GET /c = %d %q, want %d\n%s", code, body, want, n.logs.String())
				}
				return n
			}

			n := serving(http.StatusOK)
			n.eventually("Last-Known-Good written", func() bool { return f.lastKnownGood(t.Context()) != "" })
			before := f.lastKnownGood(t.Context())
			n.stop()

			// A regular file is in the place of the cache's directory.
			cache := filepath.Join(f.data, "cache")
			if err := os.RemoveAll(cache); err != nil {
				t.Fatal(err)
			}
			writeFile(t, cache, "")
			write(t, f)
			n = serving(http.StatusForbidden)
			failed := func() bool { return len(records(n.logs.String(), "Last-Known-Good write failed")) >= 3 }
			n.eventually("the writes failed", failed)
			if got := f.lastKnownGood(t.Context()); got != before {
				t.Errorf("Last-Known-Good = %s while the cache lacks the artifact, want %s, the one before", got, before)
			}
			for _, r := range records(n.logs.String(), "Last-Known-Good write failed") {
				if r["reason"] != "lkg_write_failed" || !strings.Contains(fmt.Sprint(r["error"]), "artifact cache") {
					t.Errorf("failed write logged as %v, want the artifact cache under lkg_write_failed", r)
				}
			}
			n.stop()

			unparsable()
			serving(http.StatusOK).stop()

			write(t, f)
			n = serving(http.StatusForbidden)
			n.eventually("a write failed", func() bool { return len(records(n.logs.String(), "Last-Known-Good write failed")) > 0 })
			if err := os.Remove(cache); err != nil {
				t.Fatal(err)
			}
			n.eventually("the Revision as Last-Known-Good", func() bool { return f.lastKnownGood(t.Context()) != before })
			n.stop()

			unparsable()
			down.Store(true)
			asked := len(s.Requests())
			serving(http.StatusForbidden).stop()
			if got := len(s.Requests()) - asked; got != 0 {
				t.Errorf("the restart asked the registry %d times, want none", got)
			}
		})
	}
}

// handoverPeer is the other process of a handover, played by the test on one
// connection of the handover socket.
type handoverPeer struct {
	t *testing.T
	c net.Conn
	r *bufio.Reader
}

// newHandoverPeer returns the peer on c, whose messages realBound bounds.
func newHandoverPeer(t *testing.T, c net.Conn) handoverPeer {
	t.Helper()
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetDeadline(time.Now().Add(realBound)); err != nil {
		t.Fatal(err)
	}
	return handoverPeer{t: t, c: c, r: bufio.NewReader(c)}
}

// send sends a message of type typ with members.
func (p handoverPeer) send(typ string, members map[string]any) {
	p.t.Helper()
	m := map[string]any{"type": typ}
	for k, v := range members {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.c.Write(append(b, '\n')); err != nil {
		p.t.Fatal(err)
	}
}

// receive returns the next message, which is of type typ.
func (p handoverPeer) receive(typ string) map[string]any {
	p.t.Helper()
	line, err := p.r.ReadBytes('\n')
	if err != nil {
		p.t.Fatalf("waiting for %s: %v", typ, err)
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil || m["type"] != typ {
		p.t.Fatalf("handover message %s, %v, want type %s", line, err, typ)
	}
	return m
}

// acceptedPeer returns the new process that the holder on f accepted, and the
// holder's accepted message.
func acceptedPeer(t *testing.T, f fixture) (handoverPeer, map[string]any) {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", filepath.Join(f.data, "handover.sock"))
	if err != nil {
		t.Fatal(err)
	}
	p := newHandoverPeer(t, conn)
	ready := map[string]any{"version": "test", "pid": testPID, "markers": handover.Markers(), "activeDigest": nil}
	p.send(handover.TypeReady, ready)
	ready["activeDigest"] = p.receive(handover.TypeReload)["digest"]
	p.send(handover.TypeReady, ready)
	return p, p.receive(handover.TypeAccepted)
}

// serving waits until the Node holds the Revision of its source and serves the
// handover socket, on a clock that stands still for its Plugins.
func (n *testNode) serving() {
	n.t.Helper()
	n.still("the Revision activated and the handover socket serving", func() bool {
		logs := n.logs.String()
		return len(records(logs, "revision activated")) == 1 && len(records(logs, "handover socket serving")) == 1
	})
}

// TestRunHolderReportsPluginMemory checks the usage a lock holder reports to
// a new process (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "Handover protocol"): pluginMemoryBytes is what its Plugin instances
// reserve of limits.maxPluginMemoryBytes.
func TestRunHolderReportsPluginMemory(t *testing.T) {
	signer := signingtest.NewKey(t)
	s, image := pushPlugin(t, denyGuest(), signer)
	f := newFixture(t, upstreamServer(t).Listener.Addr().String())
	writePluginBundle(t, f, image)
	holder := startNode(t, pluginEnv(t, f, signer), func(p *process) { p.roots = s.RootCAs() })
	holder.serving()
	succ, accepted := acceptedPeer(t, f)
	// The pool of the one plugin Policy warmed one instance.
	if got := accepted["pluginMemoryBytes"]; got != float64(pluginhost.DefaultMemoryBytes) {
		t.Errorf("pluginMemoryBytes = %v, want the one instance's %d", got, pluginhost.DefaultMemoryBytes)
	}
	// The new process goes before it listens, so the holder serves on.
	_ = succ.c.Close()
	if code := holder.stop(); code != ExitOK {
		t.Errorf("Run() = %d, want %d\n%s", code, ExitOK, holder.logs.String())
	}
}

// TestRunHolderGivesBackPluginMemory checks that the Plugin memory of a lock
// holder goes to the new process with its connections
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "In-place
// handover"): accepted reports the whole of limits.maxPluginMemoryBytes when
// the holder's pools needed it within the last minute, and once the holder
// steered its connections away and serves none, the usage it reports falls to
// one idle instance per pool.
func TestRunHolderGivesBackPluginMemory(t *testing.T) {
	const pools, instance = 4, float64(pluginhost.DefaultMemoryBytes)
	signer := signingtest.NewKey(t)
	s, image := pushPlugin(t, holdGuest(), signer)
	f := newFixture(t, upstreamServer(t).Listener.Addr().String())
	// Two instances are a pool's share of the cap: the one a call takes and
	// the idle one the pool manager makes beside it.
	pluginBundle{image: image, nodeCap: "128Mi", capabilities: "clock.read, log.write", policies: pools}.write(t, f)
	holder := startNode(t, pluginEnv(t, f, signer), func(p *process) { p.roots = s.RootCAs() })
	holder.serving()
	served := make(chan string, 1)
	go func() {
		c := client()
		c.Timeout = realBound // The request is open while the pools fill.
		code, _, body := getWith(t.Context(), c, "http://127.0.0.1:"+strconv.Itoa(f.webPort)+"/a", false)
		served <- strconv.Itoa(code) + " " + body
	}()
	for i := range pools {
		// The request passes one Policy after the other. Its call holds an
		// instance of the Policy's pool for as long as the pool manager
		// takes to make the other one.
		holder.still("two instances in pool "+strconv.Itoa(i), func() bool {
			logs := holder.logs.String()
			return strings.Count(logs, callHeld) == i+1 && strings.Count(logs, instanceMade) == pools+i+1
		})
		holder.clk.Advance(time.Millisecond)
	}
	if got := <-served; got != "200 orders:/a" {
		t.Fatalf("GET /a = %q, want the Upstream's answer", got)
	}

	succ, accepted := acceptedPeer(t, f)
	if got := accepted["pluginMemoryBytes"]; got != 2*pools*instance {
		t.Errorf("accepted with pluginMemoryBytes %v, want the two instances of each pool, %v", got, 2*pools*instance)
	}
	succ.send(handover.TypeListening, nil)
	usage := make(chan any, 64) // More than the reports of a whole handover.
	go func() {
		defer close(usage)
		for {
			line, err := succ.r.ReadBytes('\n')
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(line, &m) == nil && m["type"] == handover.TypeUsage {
				usage <- m["pluginMemoryBytes"]
			}
		}
	}()
	var last any
	holder.eventually("a usage of one instance per pool", func() bool {
		select {
		case last = <-usage:
		default:
		}
		return last == pools*instance
	})
	if code := holder.stop(); code != ExitOK {
		t.Errorf("Run() = %d, want %d\n%s", code, ExitOK, holder.logs.String())
	}
	// Until the holder closes the connection no closed instance comes back; a
	// last usage may follow the end of its Plugin host, which holds nothing.
	for last = range usage {
		if n, ok := last.(float64); !ok || n > pools*instance {
			t.Errorf("a later usage with pluginMemoryBytes %v, want at most %v", last, pools*instance)
		}
	}
}

// TestRunSuccessorSharesPluginMemory checks a handover successor's Plugin
// memory (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "In-place handover"): beside a holder whose instances reserve all of
// limits.maxPluginMemoryBytes it keeps the instance it warmed and makes no
// other, so a call that finds that one busy is RZ-PLG-004, and once the
// holder is gone it makes the next one.
func TestRunSuccessorSharesPluginMemory(t *testing.T) {
	signer := signingtest.NewKey(t)
	s, image := pushPlugin(t, spinGuest(), signer)
	f := newFixture(t, upstreamServer(t).Listener.Addr().String())
	pluginBundle{image: image, limits: "{timeout: 1s}", policies: 1}.write(t, f)

	// The test is the holder: it has the lock and the handover socket, and no
	// active Revision, so the successor boots the source.
	dir, err := nodedir.Open(f.data)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := dir.TryLock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(f.data, "handover.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	if err := l.SetDeadline(time.Now().Add(realBound)); err != nil {
		t.Fatal(err)
	}
	succ := startNode(t, pluginEnv(t, f, signer), func(p *process) { p.roots = s.RootCAs() })
	conn, err := l.Accept()
	if err != nil {
		t.Fatalf("the successor did not connect: %v\n%s", err, succ.logs.String())
	}
	holder := newHandoverPeer(t, conn)
	holder.receive(handover.TypeReady)
	holder.send(handover.TypeAccepted, map[string]any{
		"connections": 0, "inflightUnits": 0, "bufferedBytes": 0, "pluginMemoryBytes": pluginhost.DefaultNodeCap, "rssBytes": 0,
	})
	holder.receive(handover.TypeListening)

	// Two calls at once, whichever comes first spinning in the one instance.
	ctx := t.Context()
	answers := make(chan string, 2)
	call := func() {
		go func() {
			_, _, body := get(ctx, "http://127.0.0.1:"+strconv.Itoa(f.webPort)+"/a", false)
			answers <- body
		}()
	}
	call()
	call()
	var refused string
	succ.poll("a call that finds no instance", time.Millisecond, func() bool {
		select {
		case refused = <-answers:
		default:
			return false
		}
		if strings.Contains(refused, pluginhost.CodeNoInstance) {
			call() // Its wait ended before the pool manager met the cap.
			return false
		}
		return true
	})
	if !strings.Contains(refused, pluginhost.CodeCapRefused) {
		t.Errorf("a call beside a holder that reserves the whole cap = %s, want %s", refused, pluginhost.CodeCapRefused)
	}
	reserved := func() string {
		_, _, body := get(ctx, "http://127.0.0.1:"+strconv.Itoa(f.adminPort)+admin.PathMetrics, true)
		return linesOf(body, "ruralz_plugin_memory_reserved_bytes{")
	}
	if got := reserved(); !strings.HasSuffix(got, " 1.6777216e+07") {
		t.Errorf("Plugin memory beside the holder:%s\nwant the one instance's 16 MiB", got)
	}

	// A call that gets an instance spins until limits.timeout. The first one
	// does so in the instance that stayed; another needs the restored cap,
	// for one beside it or in its place.
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	holder.send(handover.TypeReleased, nil)
	_ = conn.Close()
	call()
	ran := 0
	succ.eventually("a call that gets a new instance once the holder is gone", func() bool {
		select {
		case body := <-answers:
			if strings.Contains(body, pluginhost.CodeDeadline) {
				ran++
			} else {
				call()
			}
		default:
		}
		return ran == 2
	})
	if code := succ.stop(); code != ExitOK {
		t.Errorf("Run() = %d, want %d\n%s", code, ExitOK, succ.logs.String())
	}
}

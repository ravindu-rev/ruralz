// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch/launchtest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// lockedBuffer is a buffer safe for concurrent use.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// The process settings that say what the launched ruralzd reads.
const (
	configSetting   = "RURALZ_CONFIG"
	messagesSetting = "RURALZ_TEST_MESSAGES"
)

// withoutSources is a Bundle without an event source, withSources one that reads a topic and
// gives the messages to an HTTP service, and overlaidSources makes the second of the first.
const (
	withoutSources  = ofEdge + withListener + withUpstreams
	withSources     = ofEdge + withListener + withSource + withUpstreams + withRoute
	overlaidSources = ofEdge + withSource + withRoute

	ofEdge       = "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata: {name: edge}\nspec:\n"
	withListener = `  listeners: [{name: http, protocol: http, port: 8080}]
  stateStore: {driver: redis, url: {secretRef: {provider: env, name: RURALZ_SECRET_STATE}}}
`
	withSource    = "  eventSources: [{name: orders, upstream: kafka, topics: [shop.orders], group: edge}]\n"
	withUpstreams = `---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: kafka}
spec: {protocol: kafka, endpoints: [{address: "kafka.shop.example:9092"}]}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: shop}
spec: {protocol: http, endpoints: [{address: "shop.example:8080"}]}
`
	withRoute = `---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: orders}
spec: {match: {topic: shop.orders}, eventSources: [orders], upstreams: [{name: shop}]}
`
)

// The cases of these tests, none of which runs: the ruralzd ends before it is ready.
const (
	oneRequest = "{name: a, request: {method: GET, path: /x}, expect: {status: 404}}"
	oneMessage = "{name: a, protocol: message, request: {topic: shop.orders, body: an order}}"
	oneDevice  = "{name: a, protocol: mqtt, request: {topic: shop.orders, body: an order}}"
)

// another is a build that serves no event source and sends no message.
func another() milestone.Serving { return milestone.Serving{Release: 3} }

// launched runs ruralz test run --bundle on the files of a Bundle, with the one case c and args,
// in the place of the build that serves what serving says and with p as its ruralzd, to its end.
// The environment of the command says itself how a ruralzd is to take its messages, which
// no child may take over.
func launched(t *testing.T, serving milestone.Serving, p *launchtest.Program, files map[string]string, c string, args ...string) invocation {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	for name, content := range files {
		write(t, dir, name, content)
	}
	for i := range args {
		args[i] = strings.ReplaceAll(args[i], "DIR", dir)
	}
	o := Options{Clock: still(), Serving: &serving, Serves: serving.Serves}
	stdout, stderr := &lockedBuffer{}, &lockedBuffer{}
	sio := command.NewIO(stdout, stderr, append(p.Environ(), messagesSetting+"=false"), epoch, "linux")
	all := slices.Concat([]string{"test", "run", "--bundle", filepath.Join(dir, "bundle"), "--ruralzd", p.Path}, args,
		[]string{write(t, dir, "cases.yaml", caseFileOf(c))})
	code := command.Execute(t.Context(), sio, "ruralz", Specs(o), all)
	return invocation{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// TestBundleRunReadsNoTopic: ruralz test run takes no message from the brokers of its Bundle,
// whatever this build of it serves and however the Bundle gets its event sources and its content.
// It starts a ruralzd that knows RURALZ_TEST_MESSAGES with that setting, and one that would
// ignore it not at all, which it says.
func TestBundleRunReadsNoTopic(t *testing.T) {
	descriptors := descriptortest.Named("cart")
	whole := map[string]string{"bundle/ruralz.yaml": withSources}
	for _, tc := range []struct {
		name    string
		serving milestone.Serving
		files   map[string]string
		one     string
		args    []string
	}{
		{"a build that serves no event source", another(), whole, oneRequest, nil},
		{"a build that serves them", milestone.Preview(), whole, oneRequest, nil},
		{"a message case", milestone.Preview(), whole, oneMessage, nil},
		{"an event source of the overlay", another(), map[string]string{
			"bundle/ruralz.yaml": withoutSources, "bundle/overlays/prod/events.yaml": overlaidSources,
			"environments.yaml": "apiVersion: ruralz/v1beta1\nkind: Environment\nmetadata: {name: prod}\nspec: {}\n",
		}, oneRequest, []string{"--environments", "DIR/environments.yaml", "--env", "prod"}},
		{"pinned content", another(), map[string]string{
			"bundle/ruralz.yaml": withSources, "bundle/pb/cart.pb": descriptors,
			"bundle/cart.yaml": "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: cart}\nspec:\n  protocol: grpc\n  endpoints: [{address: \"cart:9090\"}]\n" +
				"  grpc: {descriptors: {file: pb/cart.pb, digest: \"" + revision.Sum([]byte(descriptors)).String() + "\"}}\n",
		}, oneRequest, nil},
		{"secret overrides", another(), map[string]string{
			"bundle/ruralz.yaml": withSources, "overrides.yaml": "env:RURALZ_SECRET_STATE: state-url\n", "state-url": "redis://127.0.0.1:6379\n",
		}, oneRequest, []string{"--secret-overrides", "DIR/overrides.yaml"}},
		{"a State Store in memory", another(), whole, oneRequest, []string{"--memory-state-store"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := launchtest.NewProgram(t, configSetting, messagesSetting)
			r := launched(t, tc.serving, p, tc.files, tc.one, slices.Clone(tc.args)...)
			if want := "ruralz test run: ruralzd exited before it was ready: exit status 1\n"; r.code != command.ExitNoResult || r.stdout != "" || !strings.HasSuffix(r.stderr, want) {
				t.Errorf("exit %d, stdout %q, stderr\n%s\nwant 2 with %q at the end", r.code, r.stdout, r.stderr, want)
			}
			starts := p.Starts(t)
			if len(starts) != 2 || len(starts[0].Args) != 1 || len(starts[1].Args) != 0 {
				t.Fatalf("the ruralzd was started with %v, want the question for its settings, then once without arguments", starts)
			}
			if v, _ := starts[1].Has(messagesSetting); v != "true" {
				t.Errorf("the ruralzd has %s=%q, want true", messagesSetting, v)
			}

			p = launchtest.NewProgram(t, configSetting)
			r = launched(t, tc.serving, p, tc.files, tc.one, slices.Clone(tc.args)...)
			if want := "ruralz test run: " + p.Path + " does not know RURALZ_TEST_MESSAGES, so it would read the topics of the Bundle's event sources from their brokers; " +
				"launch the ruralzd of the same release with --ruralzd PATH\n"; r.code != command.ExitNoResult || r.stdout != "" || !strings.HasSuffix(r.stderr, want) {
				t.Errorf("with a ruralzd that does not know the setting: exit %d, stdout %q, stderr\n%s\nwant 2 with %q at the end", r.code, r.stdout, r.stderr, want)
			}
			if starts := p.Starts(t); len(starts) != 1 || len(starts[0].Args) != 1 {
				t.Errorf("a ruralzd that does not know the setting was started with %v, want the question alone", starts)
			}
		})
	}
}

// TestBundleRunWithoutEventSources: the ruralzd of a Bundle without an event source starts at
// once, whether it knows RURALZ_TEST_MESSAGES or not, and never with the setting.
func TestBundleRunWithoutEventSources(t *testing.T) {
	for name, settings := range map[string][]string{
		"a ruralzd that knows the setting": {configSetting, messagesSetting}, "one that does not know it": {configSetting},
	} {
		for _, serving := range []milestone.Serving{another(), milestone.Preview()} {
			p := launchtest.NewProgram(t, settings...)
			r := launched(t, serving, p, map[string]string{"bundle/ruralz.yaml": withoutSources}, oneRequest)
			starts := p.Starts(t)
			if r.code != command.ExitNoResult || len(starts) != 1 || len(starts[0].Args) != 0 {
				t.Fatalf("%s: exit %d, want 2; the ruralzd was started with %v, want once without arguments\n%s", name, r.code, starts, r.stderr)
			}
			if v, ok := starts[0].Has(messagesSetting); ok {
				t.Errorf("%s: the ruralzd has %s=%s", name, messagesSetting, v)
			}
		}
	}
}

// TestBundleRunOfABuildWithoutMessages: a build that sends no messages says so by itself for a
// case file that has one, and starts nothing.
func TestBundleRunOfABuildWithoutMessages(t *testing.T) {
	for protocol, one := range map[string]string{"mqtt": oneDevice, "message": oneMessage} {
		p := launchtest.NewProgram(t, configSetting, messagesSetting)
		r := launched(t, another(), p, map[string]string{"bundle/ruralz.yaml": withSources}, one)
		if want := "protocol " + protocol + " is Planned (M4: Event ingress)\n"; r.code != command.ExitNoResult || r.stdout != "" || !strings.HasSuffix(r.stderr, want) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q, want 2 with %q", protocol, r.code, r.stdout, r.stderr, want)
		}
		if starts := p.Starts(t); len(starts) != 0 {
			t.Errorf("%s: the ruralzd was started with %v", protocol, starts)
		}
	}
}

// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package resolver

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/secret"
)

// fakeRemote is a secret.Remote over scripted secrets: Read returns a
// secret's current values at a new State, and Follow registers its
// observer for the test to drive and blocks until its context ends.
type fakeRemote struct {
	mu        sync.Mutex
	secrets   map[string]map[string]string
	errs      map[string]error
	reads     map[string]int
	version   int
	observers map[string]func(secret.Entries, error)
	froms     map[string]any
	started   chan string
	stopped   chan string
}

func newFakeRemote() *fakeRemote {
	return &fakeRemote{
		secrets:   map[string]map[string]string{},
		errs:      map[string]error{},
		reads:     map[string]int{},
		observers: map[string]func(secret.Entries, error){},
		froms:     map[string]any{},
		started:   make(chan string, 64),
		stopped:   make(chan string, 64),
	}
}

func (f *fakeRemote) set(name string, values map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secrets[name] = values
}

// entries returns values as Entries at a new State.
func (f *fakeRemote) entries(values map[string]string) secret.Entries {
	f.version++
	e := secret.Entries{Values: map[string][]byte{}, State: "v" + strconv.Itoa(f.version)}
	for k, v := range values {
		e.Values[k] = []byte(v)
	}
	return e
}

// Read implements secret.Remote.
func (f *fakeRemote) Read(_ context.Context, name string) (secret.Entries, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads[name]++
	if err := f.errs[name]; err != nil {
		return secret.Entries{}, err
	}
	values, ok := f.secrets[name]
	if !ok {
		return secret.Entries{}, errors.New("Secret " + name + " not found")
	}
	return f.entries(values), nil
}

// Follow implements secret.Remote.
func (f *fakeRemote) Follow(ctx context.Context, name string, from secret.Entries, observe func(secret.Entries, error)) {
	f.mu.Lock()
	f.observers[name] = observe
	f.froms[name] = from.State
	f.mu.Unlock()
	f.started <- name
	<-ctx.Done()
	f.stopped <- name
}

func (f *fakeRemote) readCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[name]
}

// emit observes values (or err) for the followed secret name.
func (f *fakeRemote) emit(t *testing.T, name string, values map[string]string, err error) {
	t.Helper()
	f.mu.Lock()
	observe := f.observers[name]
	var e secret.Entries
	if err == nil {
		e = f.entries(values)
	}
	f.mu.Unlock()
	if observe == nil {
		t.Fatalf("%s is not followed", name)
	}
	observe(e, err)
}

// waitName waits for name on ch.
func waitName(t *testing.T, ch <-chan string, name, what string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case got := <-ch:
			if got == name {
				return
			}
		case <-deadline:
			t.Fatalf("%s never %s", name, what)
		}
	}
}

// remoteHarness is a harness with fake kubernetes and vault providers
// whose cycles run with a context the test's end cancels, after which the
// followers are waited for.
type remoteHarness struct {
	*harness
	kube, vault *fakeRemote
	ctx         context.Context
}

func newRemoteHarness(t *testing.T) *remoteHarness {
	t.Helper()
	h := &remoteHarness{kube: newFakeRemote(), vault: newFakeRemote(), ctx: t.Context()}
	h.harness = newHarness(t, func(c *Config) { c.Kubernetes, c.Vault = h.kube, h.vault })
	t.Cleanup(func() {
		h.r.mu.Lock()
		h.r.stopFollowersLocked()
		h.r.mu.Unlock()
		h.r.followers.Wait()
	})
	return h
}

// activate activates st and runs one cycle, which starts its followers.
func (h *remoteHarness) activate(st secret.Store) {
	h.r.Activate(st)
	h.r.cycle(h.ctx)
}

func kubeRef(name, key string) secret.Ref {
	return secret.Ref{Provider: providerKubernetes, Name: name, Key: key}
}

func vaultRef(name, key string) secret.Ref {
	return secret.Ref{Provider: providerVault, Name: name, Key: key}
}

func TestRemoteResolveReadsEachSecretOnce(t *testing.T) {
	// The keys of one Secret come from one read; each value is its key's.
	h := newRemoteHarness(t)
	h.kube.set("llm-keys", map[string]string{"anthropic": "a-key", "openai": "o-key"})
	a, o := kubeRef("llm-keys", "anthropic"), kubeRef("llm-keys", "openai")
	st := h.resolve(use(a, secret.KindOpaque), use(o, secret.KindOpaque))
	if get(t, st, a) != "a-key" || get(t, st, o) != "o-key" {
		t.Errorf("values = %q, %q", get(t, st, a), get(t, st, o))
	}
	if n := h.kube.readCount("llm-keys"); n != 1 {
		t.Errorf("reads = %d, want 1", n)
	}
}

func TestRemoteResolveFailures(t *testing.T) {
	// A missing key, a key-less reference and a failed read are 026, each
	// naming the reason and never a value.
	h := newRemoteHarness(t)
	h.vault.set("kv/data/app", map[string]string{"password": "s3cr3t-value"})
	h.kube.errs["gone"] = errors.New("Secret ns/gone not found")
	diags := h.resolveDiags(
		use(vaultRef("kv/data/app", "user"), secret.KindOpaque),
		use(vaultRef("kv/data/app", ""), secret.KindOpaque),
		use(kubeRef("gone", "k"), secret.KindOpaque),
	)
	text := diagText(diags)
	for _, want := range []string{
		`secretRef vault:kv/data/app#user: the secret holds no such key "user"`,
		"secretRef vault:kv/data/app: a kubernetes or vault reference needs a key",
		"secretRef kubernetes:gone#k: Secret ns/gone not found",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostics lack %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "s3cr3t-value") {
		t.Errorf("diagnostics repeat a value:\n%s", text)
	}
	if n := len(h.r.groups); n != 0 {
		t.Errorf("a failed Resolve left %d followed secrets", n)
	}
}

func TestRemoteFollowedFromItsRead(t *testing.T) {
	// Activate follows each remote secret from the State its read
	// returned, and an observed value rotates every reference.
	h := newRemoteHarness(t)
	h.kube.set("tls", map[string]string{"key": "k1"})
	ref := kubeRef("tls", "key")
	st := h.resolve(use(ref, secret.KindOpaque))
	var got []string
	stop := st.Watch(ref, func(v secret.Value) error {
		got = append(got, string(v.Reveal()))
		return nil
	})
	defer stop()
	h.activate(st)
	waitName(t, h.kube.started, "tls", "followed")
	h.kube.mu.Lock()
	from := h.kube.froms["tls"]
	h.kube.mu.Unlock()
	if from != "v1" {
		t.Errorf("followed from %v, want the read's State v1", from)
	}
	h.kube.emit(t, "tls", map[string]string{"key": "k2"}, nil)
	if v := get(t, st, ref); v != "k2" {
		t.Errorf("value after the observation = %q, want k2", v)
	}
	h.r.cycle(h.ctx)
	if strings.Join(got, ",") != "k2" {
		t.Errorf("watcher saw %q, want k2", got)
	}
	if n := h.kube.readCount("tls"); n != 1 {
		t.Errorf("reads = %d, want only the Resolve's", n)
	}
}

func TestRemoteFailuresKeepLastValue(t *testing.T) {
	// A failure to observe, a missing key and a value the uses refuse keep
	// the last value, each distinct failure counted once and
	// secret_rotation_failed raised, until a good value clears it.
	h := newRemoteHarness(t)
	pem := newPEM(t)
	h.kube.set("tls", map[string]string{"crt": pem.cert})
	ref := kubeRef("tls", "crt")
	st := h.resolve(use(ref, secret.KindPEMCertificate))
	h.activate(st)
	waitName(t, h.kube.started, "tls", "followed")
	source := pollSource(ref)

	outage := errors.New("Secret ns/tls: the request timed out")
	h.kube.emit(t, "tls", nil, outage)
	h.kube.emit(t, "tls", nil, outage)
	if n := h.kubeN.n.Load(); n != 1 || !slices.Contains(h.status.raised(), source) {
		t.Fatalf("after a repeated outage: failures %d, degraded %v; want 1, raised", n, slices.Contains(h.status.raised(), source))
	}
	h.kube.emit(t, "tls", map[string]string{"other": "x"}, nil)
	h.kube.emit(t, "tls", map[string]string{"crt": "not a certificate"}, nil)
	if n := h.kubeN.n.Load(); n != 3 {
		t.Errorf("failures = %d, want 3 distinct ones", n)
	}
	if v := get(t, st, ref); v != pem.cert {
		t.Error("a failed rotation replaced the value")
	}
	h.kube.emit(t, "tls", map[string]string{"crt": pem.cert}, nil)
	if slices.Contains(h.status.raised(), source) {
		t.Error("secret_rotation_failed stays raised after a good value")
	}
	if !strings.Contains(h.logs.String(), msgRotationFailed) {
		t.Error("no rotation failure was logged")
	}
}

func TestRemoteNewKeyOfFollowedSecretNotReadAgain(t *testing.T) {
	// A new reference to a followed secret takes the latest observed
	// state, never a second read: the fields of one dynamic Vault secret
	// stay a pair.
	h := newRemoteHarness(t)
	h.vault.set("database/creds/app", map[string]string{"username": "u1", "password": "p1"})
	user := vaultRef("database/creds/app", "username")
	h.activate(h.resolve(use(user, secret.KindOpaque)))
	waitName(t, h.vault.started, "database/creds/app", "followed")
	h.vault.emit(t, "database/creds/app", map[string]string{"username": "u2", "password": "p2"}, nil)
	pass := vaultRef("database/creds/app", "password")
	st := h.resolve(use(user, secret.KindOpaque), use(pass, secret.KindOpaque))
	if get(t, st, user) != "u2" || get(t, st, pass) != "p2" {
		t.Errorf("pair = %q/%q, want u2/p2", get(t, st, user), get(t, st, pass))
	}
	if n := h.vault.readCount("database/creds/app"); n != 1 {
		t.Errorf("reads = %d, want 1", n)
	}
}

func TestRemoteDroppedSecretStopsFollowing(t *testing.T) {
	// A secret the newly active Store no longer references stops being
	// followed, and a late observation of it changes nothing.
	h := newRemoteHarness(t)
	h.kube.set("old", map[string]string{"k": "v"})
	h.setEnv("RURALZ_SECRET_OTHER", "env value")
	old := kubeRef("old", "k")
	st1 := h.resolve(use(old, secret.KindOpaque))
	h.activate(st1)
	waitName(t, h.kube.started, "old", "followed")
	h.kube.mu.Lock()
	observe := h.kube.observers["old"]
	h.kube.mu.Unlock()
	h.activate(h.resolve(use(envRef("RURALZ_SECRET_OTHER"), secret.KindOpaque)))
	waitName(t, h.kube.stopped, "old", "stopped")
	if n := len(h.r.groups); n != 0 {
		t.Errorf("%d secrets still followed", n)
	}
	observe(secret.Entries{Values: map[string][]byte{"k": []byte("late")}}, nil)
	if v := get(t, st1, old); v != "v" {
		t.Errorf("a dropped secret's late observation set %q", v)
	}
}

func TestRemoteActivateAppliesRefusedValue(t *testing.T) {
	// A value the active uses refused serves as soon as a Revision whose
	// uses accept it is activated, without another observation.
	h := newRemoteHarness(t)
	h.vault.set("kv/data/app", map[string]string{"key": strings.Repeat("k", 32)})
	ref := vaultRef("kv/data/app", "key")
	h.activate(h.resolve(use(ref, secret.KindAPIKey)))
	waitName(t, h.vault.started, "kv/data/app", "followed")
	h.vault.emit(t, "kv/data/app", map[string]string{"key": "short"}, nil)
	if !slices.Contains(h.status.raised(), pollSource(ref)) {
		t.Fatal("a refused value did not raise secret_rotation_failed")
	}
	st := h.resolve(use(ref, secret.KindOpaque))
	h.activate(st)
	if v := get(t, st, ref); v != "short" {
		t.Errorf("value = %q, want the value the new uses accept", v)
	}
	if slices.Contains(h.status.raised(), pollSource(ref)) {
		t.Error("secret_rotation_failed stays raised")
	}
}

func TestRemoteRunOwnsFollowers(t *testing.T) {
	// Run starts the followers after Activate and stops and waits for
	// them when its context ends.
	h := newRemoteHarness(t)
	h.kube.set("s", map[string]string{"k": "v"})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.r.Run(ctx) }()
	h.r.Activate(h.resolve(use(kubeRef("s", "k"), secret.KindOpaque)))
	waitName(t, h.kube.started, "s", "followed by Run")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
	waitName(t, h.kube.stopped, "s", "stopped by Run")
}

// TestReadsWithoutProvider checks that the secrets of a provider that the Node has and of
// one that it has not resolve at the same time: each of the latter has its reason.
func TestReadsWithoutProvider(t *testing.T) {
	kube := newFakeRemote()
	h := newHarness(t, func(c *Config) { c.Kubernetes = kube })
	var uses []secret.Use
	for _, name := range []string{"a", "b", "c", "d"} {
		kube.set(name, map[string]string{"k": "v"})
		uses = append(uses, use(kubeRef(name, "k"), secret.KindOpaque), use(vaultRef("kv/data/"+name, "k"), secret.KindOpaque))
	}
	if diags := h.resolveDiags(uses...); len(diags) != 4 {
		t.Errorf("%d findings, want one for each of the 4 vault references:\n%s", len(diags), diagText(diags))
	}
}

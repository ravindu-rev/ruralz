// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package chart

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/apiserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// TestStoredVersionOnKubernetes has the client of ruralz-control follow the
// Routes of a namespace at the API server of Kubernetes itself, while the
// version in which that stores them changes
// (docs/architecture/04-control-plane-and-gitops.md "CRD sources"). Only what
// the API server says of the stored version tells the client, and what that
// looks like is Kubernetes' own: so this holds what the other suites' test API
// server does to the original. The Routes are read, and their conditions
// written, in the stored version. A change of it, to the later one and back, is
// no change of any Route. Without the conversion webhook the Routes are read in
// the one version they are all stored in, whichever the API server would store
// them in now, and not at all while there are some of each, until the definition
// names no webhook.
func TestStoredVersionOnKubernetes(t *testing.T) {
	releases := apiserver.Selected(t)
	if len(releases) == 0 {
		t.Skip(unselected)
	}
	for _, r := range releases {
		// One after the other: each client sets the log of client-go, which is
		// that of the process.
		t.Run("v"+r.Version, func(t *testing.T) { storedVersion(t, r) })
	}
}

func storedVersion(t *testing.T, r apiserver.Release) {
	const older, newer, shop = "v1alpha1", "v1beta1", "shop"
	resource := kube.Resource{Group: "ruralz.io", Kind: "Route", Plural: "routes"}
	s := startServer(t, r, apiserver.Options{})
	t.Cleanup(s.Close)
	o := newOfficial(t, s, oneCluster())
	webhook, cut := serveConversion(t)
	none := map[string]any{"strategy": "None"}
	// store has the API server store the Routes in a version from now on, and
	// convert them as the definition's spec.conversion says.
	store := func(version string, converted map[string]any) {
		t.Helper()
		all := documents(t, crdsFile)
		text, err := kubeapi.InVersions(all[slices.IndexFunc(all, func(d string) bool { return strings.Contains(d, `"name":"`+resource.String()+`"`) })], version, older, newer)
		if err != nil {
			t.Fatal(err)
		}
		var definition map[string]any
		if err := json.Unmarshal([]byte(text), &definition); err != nil {
			t.Fatal(err)
		}
		definition["spec"].(map[string]any)["conversion"] = converted
		b, err := json.Marshal(definition)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.define(string(b)); err != nil {
			t.Fatal(err)
		}
	}
	apply := func(version, name string) {
		t.Helper()
		if err := o.apply(shop, fmt.Sprintf(`{"apiVersion":"ruralz.io/%s","kind":"Route","metadata":{"name":%q},"spec":{"match":{"path":{"prefix":"/%s"}},"upstreams":[{"name":"orders"}]}}`, version, name, name)); err != nil {
			t.Fatal(err)
		}
	}

	store(older, webhook)
	apply(older, "orders")
	objects, err := o.leader().Objects(resource.Group, older, newer)
	if err != nil {
		t.Fatal(err)
	}
	seen := &observed{held: map[string]kube.Object{}}
	ctx, cancel := context.WithCancel(t.Context())
	// After a try that failed, the client waits until the channel that hold sends
	// here, if it does, is closed.
	failed := make(chan chan struct{})
	var following sync.WaitGroup
	following.Go(func() {
		objects.Follow(ctx, resource, shop, kube.ObjectLimit{Objects: 10, Bytes: 1 << 20}, func(int) time.Duration {
			select {
			case resumed := <-failed:
				select {
				case <-resumed:
				case <-ctx.Done():
				}
			default:
			}
			return 100 * time.Millisecond
		}, seen)
	})
	defer following.Wait()
	defer cancel()
	// hold waits until a try of the client has failed, and has it begin the next
	// one only after resume.
	hold := func() (resume func()) {
		t.Helper()
		resumed := make(chan struct{})
		select {
		case failed <- resumed:
		case <-time.After(limit):
			t.Fatalf("not after %s: a try of the client fails", limit)
		}
		return func() { close(resumed) }
	}
	// reads waits until the Routes are read in a version, and checks what
	// became of them so far.
	reads := func(when, version string, changes ...string) {
		t.Helper()
		eventually(t, "the Routes are read in "+version+" "+when, func() bool {
			got, unread := seen.now()
			return unread == nil && len(got) >= len(changes) && slices.Equal(o.watched(resource.Plural), []string{version})
		})
		got, _ := seen.now()
		equal(t, "what became of the Routes "+when, got, changes)
	}
	write := func(reason string) error {
		held := seen.object("orders")
		_, err := objects.WriteConditions(t.Context(), resource, shop, held, []kube.Condition{
			{Type: "Accepted", Status: kube.ConditionTrue, Reason: reason, Message: "It is part of the Revision.", Generation: held.Generation, Since: held.Created},
		})
		return err
	}
	writes := func(when, version, reason string) {
		t.Helper()
		if err := write(reason); err != nil {
			t.Fatalf("write a condition %s: %v", when, err)
		}
		route, err := o.Get(t.Context(), "ruralz.io/"+version, resource.Plural, shop, "orders")
		if err != nil {
			t.Fatal(err)
		}
		equal(t, "the version of the condition written "+when, writtenIn(t, route, leaderName), []string{"ruralz.io/" + version})
	}

	reads("stored in it", older, "+orders")
	writes("in the stored version", older, "Built")
	reads("after the first condition", older, "+orders", "~orders")

	store(newer, webhook)
	reads("once that is the stored one", newer, "+orders", "~orders")
	writes("after the change", newer, "Accepted")
	reads("after the second condition", newer, "+orders", "~orders", "~orders")

	store(older, webhook)
	reads("once the change is undone", older, "+orders", "~orders", "~orders")
	apply(older, "returns")
	reads("with one stored in each", older, "+orders", "~orders", "~orders", "+returns")
	if _, wrong := o.conversions(); len(wrong) > 0 {
		t.Errorf("these calls of the webhook failed: %v", wrong)
	}

	// The change has the API server read the Routes from its store again. It
	// may go on answering from what it converted before without one.
	cut()
	store(newer, webhook)
	eventually(t, "the Routes are not read, as one of them needs the webhook in either version", func() bool {
		_, unread := seen.now()
		return errors.Is(unread, kube.ErrFailed) && strings.Contains(unread.Error(), "conversion webhook for ruralz.io/")
	})
	// A try goes from one version to the next. One that runs while the definition
	// changes may find only the second one readable, and the client then stays in
	// that as long as its watch does.
	resume := hold()
	store(newer, none)
	eventually(t, "the API server converts a Route without the webhook", func() bool {
		_, err := o.Get(t.Context(), "ruralz.io/"+newer, resource.Plural, shop, "returns")
		return err == nil
	})
	resume()
	reads("once the definition names no webhook", newer, "+orders", "~orders", "~orders", "+returns")

	if _, err := o.kubectl("", "delete", "routes.v1beta1.ruralz.io", "returns", "--namespace="+shop); err != nil {
		t.Fatal(err)
	}
	store(older, webhook)
	reads("the one version they are stored in", newer, "+orders", "~orders", "~orders", "+returns", "-returns")
	for version, want := range map[string]error{older: kube.ErrFailed, newer: nil} {
		if found, err := objects.Reads(t.Context(), resource, version, shop); found != (want == nil) || !errors.Is(err, want) {
			t.Errorf("a read in %s without the webhook = %t, %v, want the error %v", version, found, err, want)
		}
	}
	if err := write("Late"); !errors.Is(err, kube.ErrFailed) {
		t.Errorf("a condition of a Route that is not stored in the stored version, without the webhook: %v, want %v", err, kube.ErrFailed)
	}
	// Here the Route needs no conversion, but what its author applied does: the
	// API server compares the fields of each manager in the version of its own.
	store(newer, webhook)
	reads("the stored version again", newer, "+orders", "~orders", "~orders", "+returns", "-returns")
	if err := write("Late"); !errors.Is(err, kube.ErrFailed) {
		t.Errorf("a condition of a Route that somebody applied in the other version, without the webhook: %v, want %v", err, kube.ErrFailed)
	}

	definition, _ := o.Definition(resource.String())
	status, _ := definition["status"].(map[string]any)
	equal(t, "the versions that the definition says Routes are stored in", status["storedVersions"], any([]any{older, newer}))
}

// leaderName is the service account of the replicas, by which the client also
// names itself as the manager of the fields that it writes.
const leaderName = "ruralz-control"

// leader returns the client of a replica of Ruralz Control in the release's
// namespace, which may read the Routes and write their status.
func (o *official) leader() *kube.Client {
	o.t.Helper()
	for _, args := range [][]string{
		{"create", "serviceaccount", leaderName, "--namespace=" + namespace},
		{"create", "clusterrole", leaderName, "--verb=list,watch,patch", "--resource=routes.ruralz.io,routes.ruralz.io/status"},
		{"create", "clusterrolebinding", leaderName, "--clusterrole=" + leaderName, "--serviceaccount=" + namespace + ":" + leaderName},
	} {
		if _, err := o.kubectl("", args...); err != nil {
			o.t.Fatal(err)
		}
	}
	token, err := o.kubectl("", "create", "token", leaderName, "--namespace="+namespace)
	if err != nil {
		o.t.Fatal(err)
	}
	dir, env := o.t.TempDir(), o.Env()
	for name, content := range map[string][]byte{"token": []byte(token), "ca.crt": o.CA(), "namespace": []byte(namespace)} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			o.t.Fatal(err)
		}
	}
	client, err := kube.NewInCluster(kube.Options{
		LookupEnv:         func(name string) (string, bool) { v, ok := env[name]; return v, ok },
		ServiceAccountDir: dir, UserAgent: leaderName, QPS: -1,
	})
	if err != nil {
		o.t.Fatal(err)
	}
	return client
}

// watched returns the versions in which clients watch a kind of ruralz.io now.
func (o *official) watched(plural string) []string {
	o.t.Helper()
	page, err := o.Server.Get(o.ctx, "/metrics")
	if err != nil {
		o.t.Fatal(err)
	}
	var out []string
	for _, m := range regexp.MustCompile(`(?m)^apiserver_longrunning_requests\{(.*),version="(\w+)"\} [1-9]`).FindAllStringSubmatch(string(page), -1) {
		if strings.Contains(m[1], `group="ruralz.io",resource="`+plural+`"`) && strings.Contains(m[1], `verb="WATCH"`) {
			out = append(out, m[2])
		}
	}
	return out
}

// writtenIn returns the versions in which a manager wrote fields of an object.
func writtenIn(t *testing.T, object map[string]any, manager string) []string {
	t.Helper()
	meta, _ := object["metadata"].(map[string]any)
	managers, _ := meta["managedFields"].([]any)
	var out []string
	for _, m := range managers {
		if entry := m.(map[string]any); entry["manager"] == manager {
			out = append(out, entry["apiVersion"].(string))
		}
	}
	return out
}

// serveConversion serves the conversion webhook of Ruralz Control until cut, or
// the end of t. It returns the spec.conversion of a definition that names it.
func serveConversion(t *testing.T) (named map[string]any, cut func()) {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Issue(pki.LeafOptions{IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, Server: true})
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := leaf.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := conversion.NewWebhook(conversion.WebhookOptions{Converters: convert.DefaultFor(milestone.Released())})
	server, limited := h.Server(ln, func() (*tls.Certificate, error) { return &certificate, nil }, slog.DiscardHandler)
	var serving sync.WaitGroup
	serving.Go(func() { _ = server.ServeTLS(limited, "", "") })
	cut = func() {
		_ = server.Close()
		serving.Wait()
	}
	t.Cleanup(cut)
	return map[string]any{"strategy": "Webhook", "webhook": map[string]any{
		"conversionReviewVersions": []string{"v1"},
		"clientConfig":             map[string]any{"url": "https://" + ln.Addr().String() + conversion.Path, "caBundle": ca.CertPEM},
	}}, cut
}

// observed is what a Follow told of the objects of a kind.
type observed struct {
	mu sync.Mutex
	// held are the newest states by name.
	held map[string]kube.Object
	// changes are what became of them, in order: a name after "+" is that of a
	// new object, after "~" of one that changed, after "-" of one that is gone,
	// and after "!" of one that is another in another version.
	changes []string
	// unread is why the last read failed, nil once one did not.
	unread error
}

// now returns what became of the objects so far, and why they are not read now.
func (s *observed) now() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.changes), s.unread
}

// object returns the newest state of an object.
func (s *observed) object(name string) kube.Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held[name]
}

// keep notes the state of an object that was read.
func (s *observed) keep(o kube.Object) {
	was, known := s.held[o.Name]
	s.held[o.Name] = o
	switch {
	case !known:
		s.changes = append(s.changes, "+"+o.Name)
	case was.Version != o.Version:
		s.changes = append(s.changes, "~"+o.Name)
	case !reflect.DeepEqual(was, o):
		s.changes = append(s.changes, "!"+o.Name)
	}
}

// Listed implements kube.ObjectObserver.
func (s *observed) Listed(objects []kube.Object, _ bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unread = nil
	for _, name := range slices.Sorted(maps.Keys(s.held)) {
		if !slices.ContainsFunc(objects, func(o kube.Object) bool { return o.Name == name }) {
			delete(s.held, name)
			s.changes = append(s.changes, "-"+name)
		}
	}
	for _, o := range objects {
		s.keep(o)
	}
}

// Changed implements kube.ObjectObserver.
func (s *observed) Changed(o kube.Object) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unread = nil
	s.keep(o)
}

// Deleted implements kube.ObjectObserver.
func (s *observed) Deleted(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unread = nil
	delete(s.held, name)
	s.changes = append(s.changes, "-"+name)
}

// Current implements kube.ObjectObserver.
func (s *observed) Current() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unread = nil
}

// Failed implements kube.ObjectObserver.
func (s *observed) Failed(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unread = err
}

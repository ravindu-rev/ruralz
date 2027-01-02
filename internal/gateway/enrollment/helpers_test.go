// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Tests of a Control-mode Node's identity and trust, against the keys and
// signatures of a scripted Ruralz Control.

const (
	testCluster     = "prod-eu-west"
	testEnvironment = "prod"
	testVersion     = "0.2.0"
)

func start() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

// callerFunc is a Caller of one function.
type callerFunc func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error)

func (f callerFunc) Enroll(_ context.Context, req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
	return f(req)
}

// syncBuffer is a log buffer goroutines share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// rig is a Node's data directory with its Store and Enroller, and the
// deployment it enrolls with.
type rig struct {
	t    testing.TB
	clk  *clocktest.Fake
	auth *mockcontrol.Authority
	dir  *nodedir.Dir
	lock *nodedir.Lock
	log  *syncBuffer

	store    *Store
	enroller *Enroller
	// token is the token file.
	token string
	// answer answers Enroll; pins, clusters and requests are the dials it saw.
	answer   func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error)
	pins     []string
	clusters []string
	requests []*controlv1.EnrollRequest
	changes  []string
}

func newRig(t testing.TB) *rig {
	t.Helper()
	clk := clocktest.New(start())
	r := &rig{t: t, clk: clk, auth: mockcontrol.NewAuthority(t, clk, testCluster, testEnvironment), log: &syncBuffer{}}
	r.answer = r.auth.Enroll
	r.token = r.auth.TokenFile(t)
	dir, err := nodedir.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	r.dir = dir
	r.lock = takeLock(t, dir)
	r.restart()
	return r
}

// takeLock takes the data directory lock, skipping where flock is
// unsupported.
func takeLock(t testing.TB, dir *nodedir.Dir) *nodedir.Lock {
	t.Helper()
	lk, err := dir.TryLock()
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skipf("flock unsupported: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lk.Release() })
	return lk
}

// restart opens a new Store and Enroller over the data directory, as a
// process start does.
func (r *rig) restart() {
	r.t.Helper()
	log := slog.New(slog.NewTextHandler(r.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, err := NewStore(Config{
		Dir: r.dir, Lock: func() *nodedir.Lock { return r.lock }, Clock: r.clk, Logger: log,
		Changed: func(before, now *Identity) { r.changes = append(r.changes, name(before)+" to "+name(now)) },
	})
	if err != nil {
		r.t.Fatal(err)
	}
	r.store = s
	r.enroller, err = NewEnroller(EnrollerConfig{
		Store: s, Credentials: TokenFile{Path: r.token}, Version: testVersion, SchemaLevels: map[string]uint32{"ruralz/v1alpha1": 2}, Clock: r.clk, Logger: log,
		Dial: func(cred Credential) (Caller, error) {
			r.pins = append(r.pins, cred.ServerCA)
			r.clusters = append(r.clusters, cred.Cluster)
			return callerFunc(func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
				r.requests = append(r.requests, req)
				return r.answer(req)
			}), nil
		},
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// name names an identity in a change record.
func name(i *Identity) string {
	if i == nil {
		return "none"
	}
	return i.Cluster + "/" + i.Environment
}

// enroll enrolls the Node, which must succeed, and returns its identity.
func (r *rig) enroll() *Identity {
	r.t.Helper()
	if err := r.enroller.Enroll(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	return r.store.Current()
}

// newToken replaces the token file's content with a new token.
func (r *rig) newToken() {
	r.t.Helper()
	mockcontrol.WriteToken(r.t, r.token, r.auth.Token(r.t))
}

// nodeID returns the node.id of the data directory.
func (r *rig) nodeID() string {
	r.t.Helper()
	id, err := r.dir.NodeID(func() (ulid.ULID, error) { return ulid.ULID{}, errors.New("no node-id file") })
	if err != nil {
		r.t.Fatal(err)
	}
	return id.String()
}

// digest returns the digest of a small content.
func digest(content string) revision.Digest { return revision.Sum([]byte(content)) }

// wantRefusal checks that err is a refusal with CodeRefused for reason
// whose text holds text.
func wantRefusal(t *testing.T, err, reason error, text string) {
	t.Helper()
	if code, _ := errcode.CodeOf(err); code != CodeRefused || !errors.Is(err, reason) || !strings.Contains(err.Error(), text) {
		t.Errorf("err = %v (code %q), want %s for %q naming %q", err, code, CodeRefused, reason, text)
	}
}

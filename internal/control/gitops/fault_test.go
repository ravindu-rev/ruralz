// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
)

// TestRelayFault has the relay of an SSH connection panic as it reaches for its
// server: it ends the client's connection, and the panic goes on in the exchange.
func TestRelayFault(t *testing.T) {
	r, err := startRelay(t.Context(), "127.0.0.1:1", 100)
	if err != nil {
		t.Fatal(err)
	}
	r.dialer.Control = func(string, string, syscall.RawConn) error {
		goroutinetest.Panic()
		return nil
	}
	if _, answer := connect(t, r, r.user, r.password); !bytes.Equal(answer, []byte{5, 2, 1, 0}) {
		t.Errorf("the relay answers % x, want the connection to end after the password", answer)
	}
	goroutinetest.Check(t, goroutinetest.Caught(r.close))
}

// breakingStorer is a repository's storage that panics at every read.
type breakingStorer struct{ storage.Storer }

func (breakingStorer) EncodedObjectSize(plumbing.Hash) (int64, error) {
	goroutinetest.Panic()
	return 0, nil
}

// TestRepoFault has a fetch and the reads of a repository panic: no lock stays taken,
// and the next fetch replaces the repository on disk.
func TestRepoFault(t *testing.T) {
	s := gitserver.Start(t, options())
	origin := s.Create("shop")
	tip := commitText(t, origin, "first", map[string]string{"bundle/ruralz.yaml": "gateway"})
	broken := false
	r := NewRepo(t.TempDir(), overHTTPS(t, s, "shop"), func(*http.Request) (*url.URL, error) {
		if broken {
			broken = false
			goroutinetest.Panic()
		}
		return nil, nil
	})
	fetch := func() {
		if got, err := r.Fetch(t.Context(), nil); err != nil || got != tip {
			t.Errorf("Fetch = %s, %v, want %s", got, err, tip)
		}
	}
	fetch()
	for name, use := range map[string]func(){
		"a fetch": func() {
			broken = true
			_, _ = r.Fetch(t.Context(), nil)
		},
		"a read": func() {
			r.git.Storer = breakingStorer{r.git.Storer}
			_, _ = r.Commit(tip)
		},
		"the size of a file": func() {
			r.git.Storer = breakingStorer{r.git.Storer}
			_, _ = r.size(plumbing.NewHash(tip))
		},
	} {
		asked := len(origin.Requests())
		goroutinetest.Check(t, goroutinetest.Caught(use))
		goroutinetest.Within(t, "the fetch after the panic of "+name, fetch)
		if reqs := origin.Requests()[asked:]; len(reqs) != 1 || len(reqs[0].Haves) != 0 {
			t.Errorf("%s: the next fetch sent %+v, want it to ask for everything", name, reqs)
		}
	}
}

// twoSources gives r a second repository, payments, for the Environment of that name,
// and returns the first commit of each.
func (r *rig) twoSources(t *testing.T) (payments *gitserver.Repo, shops, others string) {
	t.Helper()
	payments = r.server.Create("payments")
	others = commitText(t, payments, "payments", map[string]string{"bundle/ruralz.yaml": gatewayDoc})
	r.cfg.Git.Bundles = []config.GitBundle{{Repository: r.repository(t, "payments"), Directory: "bundle", Environments: []string{"payments"}}}
	return payments, r.commit(t, "first", shop(map[string]string{"control/payments.yaml": paymentsDoc})), others
}

// TestFetchFault has the fetch of one Git source panic: that fetch has failed, which
// the source and the log say, the other source goes on, and the next attempt after the
// backoff gets what this one did not.
func TestFetchFault(t *testing.T) {
	r := newRig(t)
	logger, log := goroutinetest.NewLog()
	r.log = logger
	var broken atomic.Bool
	r.o.Proxy = func(req *http.Request) (*url.URL, error) {
		if strings.HasPrefix(req.URL.Path, "/shop") && broken.CompareAndSwap(true, false) {
			goroutinetest.Panic()
		}
		return nil, nil
	}
	payments, first, other := r.twoSources(t)
	r.lead(t)
	r.built(t, "prod", first)
	r.built(t, "payments", other)

	broken.Store(true)
	second := r.commit(t, "second", map[string]string{"bundle/routes.yaml": strings.Replace(routeDoc, "/orders", "/v2", 1)})
	next := commitText(t, payments, "next", map[string]string{"bundle/upstreams.yaml": strings.ReplaceAll(upstreamDoc, "${ORDERS_ADDR}", "orders:80")})
	r.pollBoth(t)
	r.built(t, "payments", next)
	source := r.server.URL("shop")
	r.until(t, "the failed fetch", func() bool {
		g := r.source(t, source)
		return g.Code == CodeFetch && strings.HasSuffix(g.Error, "panicked with a value of type string") && g.Commit == first
	})
	log.Fault(t, "Git fetch panic recovered", "repository="+source, "branch=main")
	r.advance(t, fetchBackoff)
	r.built(t, "prod", second)
	r.until(t, "the source to recover", func() bool { return r.source(t, source).Code == "" })
	r.halt()
	if failed := slices.DeleteFunc(slices.Clone(r.fetches), func(ok bool) bool { return ok }); len(failed) != 1 {
		t.Errorf("the fetches were %v, want one that failed", r.fetches)
	}
}

// TestPassFault has the pass over the branches panic: it has failed, and runs again
// after the backoff.
func TestPassFault(t *testing.T) {
	r := newRig(t)
	logger, log := goroutinetest.NewLog()
	r.log = logger
	r.breakKeys(1)
	first := r.commit(t, "first", shop(nil))
	r.lead(t)
	r.due(t, passBackoff)
	log.Fault(t, "Git source panic recovered")
	if b := r.builds(t, "prod"); len(b) != 0 {
		t.Errorf("prod has the builds %+v before its definition is in force", b)
	}
	r.clk.Advance(passBackoff)
	for _, name := range []string{"dev", "prod"} {
		if b := r.built(t, name, first); !b.Succeeded() {
			t.Errorf("%s built %+v after the backoff", name, b)
		}
	}
}

// breakKeys has the n-th question from now on for the keys of users panic, of which a
// pass asks one for each span of commits whose authors it looks up.
func (r *rig) breakKeys(n int) {
	next, asked := r.o.SigningKeys, 0
	r.o.SigningKeys = func() ([]access.SigningKey, error) {
		if asked++; asked == n {
			goroutinetest.Panic()
		}
		return next()
	}
}

// TestStepFault has one step of a pass panic: the others go on as far as they do not
// need it, and the next pass does what is left.
func TestStepFault(t *testing.T) {
	r := newRig(t)
	payments, _, _ := r.twoSources(t)
	pass := &term{c: r.Controller, polls: map[config.Repository]func(){}, retries: map[string]*retry{}}
	for _, settings := range r.cfg.Repositories() {
		pass.polls[settings] = func() {}
		r.branches[settings] = &branch{settings: settings, repo: NewRepo(t.TempDir(), settings, nil), kick: make(chan struct{}, 1)}
	}
	// run fetches both branches and runs a pass, after which the Environments have
	// so many builds.
	run := func(what string, fails bool, dev, others, prod int) {
		t.Helper()
		for _, b := range r.branches {
			tip, err := r.fetch(t.Context(), b)
			if err != nil {
				t.Fatal(err)
			}
			b.state = state{tip: tip}
		}
		now, err := pass.look()
		if err != nil {
			t.Fatal(err)
		}
		if err := pass.pass(t.Context(), now); (err != nil) != fails {
			t.Errorf("%s: the pass = %v", what, err)
		}
		if d, o, p := len(r.builds(t, "dev")), len(r.builds(t, "payments")), len(r.builds(t, "prod")); d != dev || o != others || p != prod {
			t.Errorf("%s: dev has %d builds, payments %d and prod %d, want %d, %d and %d", what, d, o, p, dev, others, prod)
		}
	}
	change := func(n string) {
		r.commit(t, n, map[string]string{"bundle/routes.yaml": strings.Replace(routeDoc, "/orders", "/v"+n, 1)})
		commitText(t, payments, n, map[string]string{"bundle/routes.yaml": strings.Replace(routeDoc, "/orders", "/v"+n, 1), "bundle/upstreams.yaml": upstreamDoc})
	}
	run("the first commits", false, 1, 1, 1)

	change("2")
	logger, log := goroutinetest.NewLog()
	r.log = logger
	r.breakKeys(1)
	run("the definitions panic", true, 1, 2, 1)
	log.Fault(t, "Git source panic recovered")
	run("the pass after it", false, 2, 2, 2)

	change("3")
	logger, log = goroutinetest.NewLog()
	r.log = logger
	r.breakKeys(2)
	run("the build of payments panics", true, 3, 2, 3)
	log.Fault(t, "Git source panic recovered", "environment=payments")
	run("the pass after that", false, 3, 3, 3)
}

// TestTermFault has the loop of a term or that of a fetch panic outside of a fetch and
// of a pass: the panic goes on in Run once everything has ended, and the next term
// finds nothing held.
func TestTermFault(t *testing.T) {
	for name, breaks := range map[string]func(o *Options, breaks func()){
		"the loop": func(o *Options, breaks func()) {
			o.Trust = func() string {
				breaks()
				return ""
			}
		},
		"a fetch's loop": func(o *Options, breaks func()) { o.Fetched = func(bool) { breaks() } },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			_, first, other := r.twoSources(t)
			var broken atomic.Bool
			breaks(&r.o, func() {
				if broken.CompareAndSwap(false, true) {
					goroutinetest.Panic()
				}
			})
			goroutinetest.Check(t, goroutinetest.Run(t, "the term", func() { r.Run(t.Context()) })())
			r.lead(t)
			r.built(t, "prod", first)
			r.built(t, "payments", other)
		})
	}
}

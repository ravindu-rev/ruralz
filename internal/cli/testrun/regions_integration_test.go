// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && unix

package testrun

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// TestDividedQuotaCases checks that the cases beside the example Bundle of a
// divided Quota pass against it, run for the Environment of each Region as
// docs/architecture/11-scalability-and-distributed-state.md "Divided Quota
// example Bundle" has an operator run them: each Node tells the share of its own
// Region. So the cases of one Region fail in the other one. The service behind
// the Route is the test's own, as is the key of the partner.
func TestDividedQuotaCases(t *testing.T) {
	builtRuralzd.NeedServed(t, milestone.Item{Milestone: 3, Track: milestone.AI})
	var mu sync.Mutex
	var asked []string
	orders := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, r.Method+" "+r.URL.Path)
	}))
	t.Cleanup(orders.Close)

	const key = "key-of-partner-acme"
	dir, sum := t.TempDir(), sha256.Sum256([]byte(key))
	bundle := copied(t, dir, "multi-region/divided-quota-bundle",
		"d1bec0f9342e5607570b2636ed0256023b13be7d7d4bb45e1bed3cfee80dc1b6", hex.EncodeToString(sum[:]),
		"orders.shop.svc:8080", strings.TrimPrefix(orders.URL, "http://"),
		// No case asks the model. Nobody is at this address.
		"dialect: anthropic\n", "dialect: anthropic\n  baseUrl: https://127.0.0.1:1\n")
	environments := copied(t, dir, "multi-region/control/environments.yaml")
	write(t, dir, "tests/partner-acme.key", key)
	for _, tc := range []struct {
		env, cases string
		code       int
		want       []string
	}{
		{"prod-eu", "divided-quota-eu", command.ExitOK, []string{"2/2 cases passed\n"}},
		{"prod-us", "divided-quota-us", command.ExitOK, []string{"1/1 cases passed\n"}},
		{"prod-us", "divided-quota-eu", command.ExitNegative, []string{"FAIL ", ": counts an order against the share of prod-eu: ", "q=400000", "1/2 cases passed\n"}},
	} {
		t.Run(tc.cases+" in "+tc.env, func(t *testing.T) {
			code, stdout, stderr := runCases(t, []string{"RURALZ_SECRET_ANTHROPIC_KEY=unused"}, bundle,
				"--memory-state-store", "--environments", environments, "--env", tc.env, copied(t, dir, "tests/"+tc.cases+".yaml"))
			missing := slices.ContainsFunc(tc.want, func(want string) bool { return !strings.Contains(stdout, want) })
			if code != tc.code || missing {
				t.Errorf("exit %d, want %d with %q\n--- stdout ---\n%s\n--- stderr ---\n%s", code, tc.code, tc.want, stdout, stderr)
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if want := slices.Repeat([]string{"GET /partner/v1/orders/4711"}, 3); !slices.Equal(asked, want) {
		t.Errorf("the service was asked %q, want %q", asked, want)
	}
}

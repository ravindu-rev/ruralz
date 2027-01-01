// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// fixed is a rand.Source that always draws the same.
type fixed uint64

func (f fixed) Uint64() uint64 { return uint64(f) }

// tries goes one round and returns the addresses that were tried. outcome has
// the error of each address.
func tries(t *testing.T, r *Ring, outcome map[string]error) ([]string, error) {
	t.Helper()
	var all []string
	err := r.Round(t.Context(), func(_ context.Context, address string) error {
		all = append(all, address)
		return outcome[address]
	})
	return all, err
}

func TestRingGoesOnAfterTheLastAddress(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		away := errors.New("away")
		r := NewRing([]string{"a", "b", "c"}, fixed(1))
		// The draw of 1 is the address before the first one.
		if got, err := tries(t, r, nil); err != nil || !slices.Equal(got, []string{"c"}) {
			t.Errorf("the first round went to %v, %v", got, err)
		}
		if got, err := tries(t, r, map[string]error{"a": away}); err != nil || !slices.Equal(got, []string{"a", "b"}) {
			t.Errorf("the second round went to %v, %v", got, err)
		}
		if got, err := tries(t, r, map[string]error{"a": away, "b": away, "c": away}); !errors.Is(err, away) || !slices.Equal(got, []string{"c", "a", "b"}) {
			t.Errorf("a round without a success went to %v, %v; want each address once", got, err)
		}
	})
}

// The Nodes do not all begin with the first address of an Upstream.
func TestRingBeginsAnywhere(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first := map[string]bool{}
		for draw := range 3 {
			got, _ := tries(t, NewRing([]string{"a", "b", "c"}, fixed(draw)), nil)
			first[got[0]] = true
		}
		if len(first) != 3 {
			t.Errorf("the first tries went to %v alone", first)
		}
		if got, err := tries(t, NewRing([]string{"a"}, nil), nil); err != nil || !slices.Equal(got, []string{"a"}) {
			t.Errorf("the ring of one address went to %v, %v", got, err)
		}
	})
}

func TestRingLearnsTheAddressesOfACluster(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		away := errors.New("away")
		all := map[string]error{"a": away, "b": away, "c": away, "d": away, "e": away}
		r := NewRing([]string{"a", "b"}, fixed(1))
		r.Learn([]string{"b", "c", "d", "c"})
		if got, _ := tries(t, r, all); !slices.Equal(got, []string{"c", "d", "a", "b"}) {
			t.Errorf("the round went to %v, want each address of the cluster once", got)
		}
		r.Learn([]string{"e"})
		if got, _ := tries(t, r, all); !slices.Equal(got, []string{"e", "a", "b"}) {
			t.Errorf("the round went to %v, want the newest addresses of the cluster", got)
		}
		// The last try went to b, and then to an address that the cluster has no
		// longer.
		if got, _ := tries(t, r, map[string]error{}); !slices.Equal(got, []string{"e"}) {
			t.Errorf("the round went to %v", got)
		}
		r.Learn(nil)
		if got, _ := tries(t, r, all); len(got) != 2 {
			t.Errorf("the round went to %v, want the addresses of the Upstream", got)
		}
	})
}

func TestRingKeepsFewAddresses(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		many := make([]string, 10*mostTold)
		away := map[string]error{"own": errors.New("away")}
		for i := range many {
			many[i] = fmt.Sprint(i)
			away[many[i]] = errors.New("away")
		}
		r := NewRing([]string{"own"}, nil)
		r.Learn(many)
		if got, _ := tries(t, r, away); len(got) != mostTold+1 {
			t.Errorf("the round went to %d addresses, want %d", len(got), mostTold+1)
		}
	})
}

func TestRingStopsAtARefusedSignIn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		refused := messaging.Refused(messaging.ReasonSignIn, errors.New("wrong password"))
		r := NewRing([]string{"a", "b", "c"}, fixed(2))
		got, err := tries(t, r, map[string]error{"a": errors.New("away"), "b": refused})
		if !errors.Is(err, refused) || !slices.Equal(got, []string{"a", "b"}) {
			t.Errorf("the round went to %v, %v; want no try after the refused sign-in", got, err)
		}
	})
}

func TestRingStopsWithItsContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gone := errors.New("the client is closing")
		ctx, cancel := context.WithCancelCause(t.Context())
		n := 0
		err := NewRing([]string{"a", "b"}, nil).Round(ctx, func(ctx context.Context, _ string) error {
			n++
			cancel(gone)
			return context.Cause(ctx)
		})
		if !errors.Is(err, gone) || n != 1 {
			t.Errorf("Round = %v after %d tries", err, n)
		}
	})
}

// What an operator can act on is the error that got furthest, whichever address
// comes last.
func TestRingTellsTheErrorThatGotFurthest(t *testing.T) {
	t.Parallel()
	of := func(k resilience.Kind) *messaging.Error { return &messaging.Error{Kind: k, Err: errors.New("x")} }
	for _, tc := range []struct {
		name            string
		nearer, further error
	}{
		{"a broker that answers nothing", of(resilience.KindConnect), of(resilience.KindTimeout)},
		{"a wrong certificate", of(resilience.KindReset), of(resilience.KindTLS)},
		{"a broker that is full", of(resilience.KindTLS), messaging.Refused(messaging.ReasonQuota, errors.New("x"))},
		{"a refused sign-in", messaging.Refused(messaging.ReasonQuota, errors.New("x")), messaging.Refused(messaging.ReasonSignIn, errors.New("x"))},
		{"a broker that hung up", errors.New("x"), of(resilience.KindReset)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				for _, order := range [][2]error{{tc.nearer, tc.further}, {tc.further, tc.nearer}} {
					r := NewRing([]string{"a", "b"}, fixed(1))
					if _, err := tries(t, r, map[string]error{"a": order[0], "b": order[1]}); err != tc.further { //nolint:errorlint // The very same error.
						t.Errorf("Round = %v, want %v", err, tc.further)
					}
				}
			})
		})
	}
}

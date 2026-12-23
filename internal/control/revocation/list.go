// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/revocation"
)

// Entry is one entry of a Cluster's feed that revokes a credential.
type Entry struct {
	// ID names the entry for as long as it exists: its Cluster and
	// sequence, joined by a dot.
	ID       string          `json:"id"`
	Cluster  string          `json:"cluster"`
	Sequence uint64          `json:"sequence"`
	Item     revocation.Item `json:"item"`
	Reason   string          `json:"reason"`
	// CreatedAt and CreatedBy are when and by whom it was added.
	CreatedAt time.Time   `json:"createdAt"`
	CreatedBy audit.Actor `json:"createdBy"`
	// ExpiresAt is when it ends by itself; an entry without one holds until
	// it is collected or removed.
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
}

// State is a Cluster's feed at a glance.
type State struct {
	Cluster string `json:"cluster"`
	// Sequence is the last one, and MarkIssuedAt the issue time of the
	// newest high-water mark, MarkAgeSeconds ago.
	Sequence       uint64    `json:"sequence"`
	MarkIssuedAt   time.Time `json:"markIssuedAt"`
	MarkAgeSeconds float64   `json:"markAgeSeconds"`
	// Entries counts the entries that refuse something, in all and by type,
	// against Cap, of which ReservedKeys are kept for key entries.
	Entries      int                     `json:"entries"`
	ByType       map[revocation.Type]int `json:"byType"`
	Cap          int                     `json:"cap"`
	ReservedKeys int                     `json:"reservedKeys"`
	// KeysServed are the revoked IdP keys that a connected Node still sees
	// in their issuer's JWKS.
	KeysServed []KeyServed `json:"keysServed"`
}

// KeyServed is a revoked IdP key that its issuer still serves.
type KeyServed struct {
	EntryID string `json:"entryId"`
	Issuer  string `json:"issuer"`
	KID     string `json:"kid"`
	// Nodes is how many connected Nodes see it.
	Nodes int `json:"nodes"`
}

// Environment returns the Environment a Cluster belongs to; false when the
// Cluster does not exist.
func (s *Service) Environment(cluster string) (string, bool, error) {
	var c fleet.Cluster
	var ok bool
	var err error
	if verr := s.o.Store.View(func(v controlstore.View) {
		c, _, ok, err = fleet.Get[fleet.Cluster](v, fleet.BucketClusters, cluster)
	}); verr != nil {
		return "", false, verr
	}
	return c.Spec.Environment, ok, err
}

// entry returns the entry at position i.
func (f *feed) entry(i int) (Entry, error) {
	e, item, _, c, err := openRecord(f.recs[i].value)
	if err != nil {
		return Entry{}, errcode.Errorf(CodeUnavailable, "revocation entry %s cannot be read: %v", entryID(f.head.Cluster, f.recs[i].seq), err)
	}
	return Entry{
		ID: entryID(c.Cluster, c.Sequence), Cluster: c.Cluster, Sequence: c.Sequence, Item: item, Reason: e.Reason,
		CreatedAt: e.At, CreatedBy: e.By, ExpiresAt: item.Expires().UTC(),
	}, nil
}

// Get returns an entry that revokes a credential. It fails with
// access.ErrNotFound for one that does not exist, or that expired or was
// collected or removed, and with RZ-CP-020 while the entries cannot be
// read.
func (s *Service) Get(id string) (Entry, error) {
	if cluster, seq, ok := splitID(id); ok {
		f, err := s.feedOf(cluster)
		if err != nil {
			return Entry{}, err
		}
		if f != nil {
			if i, ok := f.find(seq); ok && f.recs[i].live(s.o.Clock.Now().UnixNano()) {
				return f.entry(i)
			}
		}
	}
	return Entry{}, fmt.Errorf("%w: revocation entry %s", access.ErrNotFound, id)
}

// Query selects entries.
type Query struct {
	// Covers reports whether the caller may see a Cluster.
	Covers func(cluster string) bool
	// Cluster and Type select one Cluster's entries and those of one of
	// revocation.Types; empty selects every one.
	Cluster string
	Type    string
	// After is the ID of the last entry of the page before, empty for the
	// first page. The entry may be gone.
	After string
	// Limit is the most entries of a page.
	Limit int
}

// selected returns the feeds a query covers, by Cluster.
func (s *Service) selected(q Query) ([]*feed, error) {
	clusters := []string{q.Cluster}
	if q.Cluster == "" {
		clusters = slices.Sorted(maps.Keys(*s.feeds.Load()))
	}
	var out []*feed
	for _, cluster := range clusters {
		if !q.Covers(cluster) {
			continue
		}
		f, err := s.feedOf(cluster)
		if err != nil {
			return nil, err
		}
		if f != nil {
			out = append(out, f)
		}
	}
	return out, s.ready()
}

// List returns a page of the entries that revoke a credential, by Cluster
// and in each the newest first, and the After of the next page, empty after
// the last one. It fails with RZ-CP-025 for an unknown Type or a malformed
// After, and with RZ-CP-020 while the entries cannot be read.
func (s *Service) List(q Query) (page []Entry, next string, err error) {
	if q.Type != "" && !slices.Contains(revocation.Types(), revocation.Type(q.Type)) {
		return nil, "", errcode.Errorf(access.CodeInvalid, "type %q is none of %v", q.Type, revocation.Types())
	}
	feeds, err := s.selected(q)
	if err != nil {
		return nil, "", err
	}
	var after string
	var seq uint64
	if q.After != "" {
		var ok bool
		if after, seq, ok = splitID(q.After); !ok {
			return nil, "", errcode.Errorf(access.CodeInvalid, "cursor %q is not one a page returned", q.After)
		}
	}
	now := s.o.Clock.Now().UnixNano()
	page = []Entry{}
	for _, f := range feeds {
		end := len(f.recs)
		switch c := cmp.Compare(f.head.Cluster, after); {
		case q.After == "" || c > 0:
		case c < 0:
			continue
		default:
			end, _ = f.find(seq)
		}
		for i := end - 1; i >= 0; i-- {
			if r := &f.recs[i]; !r.live(now) || (q.Type != "" && string(r.typ) != q.Type) {
				continue
			}
			if len(page) == q.Limit {
				return page, page[len(page)-1].ID, nil
			}
			e, err := f.entry(i)
			if err != nil {
				return nil, "", err
			}
			page = append(page, e)
		}
	}
	return page, "", nil
}

// States returns the state of the feeds a query covers, whatever its type
// and page, by Cluster. The keys served are what this replica knows, which
// on the leader is what every Node reports.
func (s *Service) States(q Query) ([]State, error) {
	feeds, err := s.selected(q)
	if err != nil {
		return nil, err
	}
	now := s.o.Clock.Now()
	out := []State{}
	for _, f := range feeds {
		st := State{
			Cluster: f.head.Cluster, Sequence: f.head.Sequence,
			MarkIssuedAt: f.mark.IssueTime.UTC(), MarkAgeSeconds: max(0, now.Sub(f.mark.IssueTime.Time)).Seconds(),
			ByType: map[revocation.Type]int{}, Cap: s.limit, ReservedKeys: s.reserved, KeysServed: []KeyServed{},
		}
		keys := map[credential]int{}
		for i := range f.recs {
			r := &f.recs[i]
			if !r.live(now.UnixNano()) {
				continue
			}
			st.Entries++
			st.ByType[r.typ]++
			if r.typ == revocation.TypeKey {
				keys[r.cred] = i
			}
		}
		if len(keys) > 0 {
			st.KeysServed = s.keysServed(f, keys)
		}
		out = append(out, st)
	}
	return out, nil
}

// keysServed returns the revoked keys of a feed, whose positions are
// known, that a connected Node still sees served, in order of sequence.
func (s *Service) keysServed(f *feed, keys map[credential]int) []KeyServed {
	out := []KeyServed{}
	live := s.o.Live()
	if live == nil {
		return out
	}
	nodes := map[int]int{}
	for _, n := range live.Nodes(f.head.Cluster) {
		if !n.Connected {
			continue
		}
		for _, k := range n.RevokedKeysServed {
			if i, ok := keys[credentialOf(revocation.Item{Type: revocation.TypeKey, Issuer: k.Issuer, KID: k.KeyID})]; ok {
				nodes[i]++
			}
		}
	}
	for _, i := range slices.Sorted(maps.Keys(nodes)) {
		item := f.item(i)
		out = append(out, KeyServed{EntryID: entryID(f.head.Cluster, f.recs[i].seq), Issuer: item.Issuer, KID: item.KID, Nodes: nodes[i]})
	}
	return out
}

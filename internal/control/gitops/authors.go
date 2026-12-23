// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/gitsig"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// authors returns who made the commits of a span
// (docs/architecture/04-control-plane-and-gitops.md "Commit authorship"):
// the user whose registered key signed a commit or who submitted it in the
// Bundle editor, verified; else its author and its committer as it names
// them, unverified. History that could not be read whole counts as one more
// unverified author.
func (c *Controller) authors(span Span) ([]fleet.Author, error) {
	ring, users, err := c.keyring()
	if err != nil {
		return nil, err
	}
	made := make([]string, len(span.Commits))
	if err := view(c.o.Store, func(v controlstore.View) error {
		for i, commit := range span.Commits {
			w, ok, err := fleet.WriteBackOf(v, commit.ID)
			if err != nil {
				return err
			}
			if ok {
				made[i] = w.User
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var out []fleet.Author
	if !span.Complete {
		out = append(out, fleet.Author{Name: "earlier commits"})
	}
	for i, commit := range span.Commits {
		if made[i] != "" {
			out = append(out, fleet.Author{User: made[i], Verified: true})
			continue
		}
		if commit.Commit == nil {
			out = append(out, fleet.Author{Name: "commit " + commit.ID})
			continue
		}
		if key, err := ring.Verify(commit.Commit); err == nil {
			out = append(out, fleet.Author{User: users[key.Fingerprint], Verified: true})
			continue
		}
		for _, who := range []gitsig.Identity{commit.Author, commit.Committer} {
			out = append(out, fleet.Author{Name: who.Name, Email: who.Email})
		}
	}
	return (fleet.Source{Authors: out}).Bounded().Authors, nil
}

// keyring returns the commit signing keys registered to users, and the user
// of each by its fingerprint.
func (c *Controller) keyring() (*gitsig.Keyring, map[string]string, error) {
	registered, err := c.o.SigningKeys()
	if err != nil {
		return nil, nil, fmt.Errorf("gitops: the commit signing keys: %w", err)
	}
	users := make(map[string]string, len(registered))
	keys := make([]gitsig.Key, len(registered))
	for i, k := range registered {
		users[k.Fingerprint] = k.User
		keys[i] = gitsig.Key{Kind: k.Kind, Fingerprint: k.Fingerprint, Public: k.PublicKey}
	}
	ring, err := gitsig.NewKeyring(keys, c.o.Clock.Now)
	if err != nil {
		return nil, nil, fmt.Errorf("gitops: the commit signing keys: %w", err)
	}
	return ring, users, nil
}

// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// role is what the release's ruralz-control pods run, control.role of the chart:
// a replica, or a regional relay.
type role controlstore.Role

const (
	roleReplica = role(controlstore.RoleReplica)
	roleRelay   = role(controlstore.RoleRelay)
)

// String returns the role's name.
func (r *role) String() string { return string(*r) }

// Set takes the value of --role.
func (r *role) Set(s string) error {
	if v := role(s); v == roleReplica || v == roleRelay {
		*r = v
		return nil
	}
	return fmt.Errorf("want %s or %s", roleReplica, roleRelay)
}

// define declares --role, which a pod of replicas may leave out.
func (r *role) define(fs *flag.FlagSet) {
	*r = roleReplica
	fs.Var(r, "role", "what the pod runs, replica or relay")
}

// roleOf returns the role that a data directory was joined with, or that of a
// replica for one that holds anything else of a deployment; it is empty for a
// directory that holds neither, such as that of an empty volume or of a join
// that did not complete.
func roleOf(dir replicadir.Dir) (role, error) {
	for _, holds := range []func() (bool, error){dir.HasControlStore, dir.OnPostgres, dir.UnfinishedRestore} {
		if has, err := holds(); err != nil {
			return "", err
		} else if has {
			return roleReplica, nil
		}
	}
	if done, err := dir.Joined(); err != nil || !done {
		return "", err
	}
	chain, err := dir.Chain(replicadir.Peer)
	if err != nil {
		return "", err
	}
	// ruralz-control judges a certificate that names no relay.
	if id, err := controlstore.PeerIdentityOf(chain[0]); err == nil && id.Role == controlstore.RoleRelay {
		return roleRelay, nil
	}
	return roleReplica, nil
}

// otherRole refuses a volume of role has in a pod that runs the role wants. The
// pod ends with it, and what the volume holds stays as it is.
func otherRole(pod string, wants, has role) error {
	claim := claimOf(pod)
	text := fmt.Sprintf("the volume of this pod, the claim %s, belongs to a %s, and control.role is %s: set control.role back to %s, or", claim, has, wants, has)
	if has == roleReplica {
		// Its Control Store may be the deployment's last.
		text += " give up the replica with everything its volume holds and"
	}
	return errors.New(text + " delete the claim " + claim + " and then the pod, which gets an empty volume")
}

// claimOf returns the name of the PersistentVolumeClaim of a pod: that of the
// StatefulSet's claim template, data, and the pod's.
func claimOf(pod string) string { return "data-" + pod }

// tokenContent is what the helper reads of a join token. internal/control/join,
// which redeems it, reads the whole.
type tokenContent struct {
	// Role is the role it admits, and Clusters are a relay's.
	Role     role      `json:"role"`
	Clusters []string  `json:"clusters"`
	Expires  time.Time `json:"expires"`
}

// readToken reads a join token. One that names no role is a replica's.
func readToken(token string) (tokenContent, error) {
	enc, ok := strings.CutPrefix(strings.TrimSpace(token), join.TokenPrefix)
	if !ok {
		return tokenContent{}, fmt.Errorf("a join token starts with %s", join.TokenPrefix)
	}
	b, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return tokenContent{}, fmt.Errorf("the join token: %w", err)
	}
	t := tokenContent{Role: roleReplica}
	if err := json.Unmarshal(b, &t); err != nil {
		return tokenContent{}, fmt.Errorf("the join token: %w", err)
	}
	if t.Expires.IsZero() || (t.Role != roleReplica && t.Role != roleRelay) {
		return tokenContent{}, errors.New("the join token lacks its expiry, or names no role")
	}
	return t, nil
}

// lacks returns the first of clusters that a relay's token does not name, ""
// when it names them all.
func (t tokenContent) lacks(clusters []string) string {
	for _, c := range clusters {
		if !slices.Contains(t.Clusters, c) {
			return c
		}
	}
	return ""
}

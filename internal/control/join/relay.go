// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package join

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// StatusRelayJoin is the kind of the request by which a replica passes the join
// of a relay on to the leader.
const StatusRelayJoin = "relay-join"

// codeInvalid is the code of a request for a token that nobody can redeem.
const codeInvalid = "RZ-CP-025"

// ErrFull refuses a relay, and a token for one, in a deployment that has as many
// as it may.
var ErrFull = fmt.Errorf("the deployment has %d relays, the most that it may have: remove one that is gone first", controlstore.MaxRelays)

// Ask sends a request of a kind to the leader and returns its answer, as
// controlstore.Replica SendStatus does.
type Ask func(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error)

// WithRelays has the Joiner take relays in too, whose joins a replica that does
// not lead passes on through ask.
func WithRelays(ask Ask) Option { return func(j *Joiner) { j.ask = ask } }

// serves refuses a relay's token in a build that serves no relay.
func (c Client) serves(t Token) error {
	serving := milestone.Current()
	if c.Serving != nil {
		serving = *c.Serving
	}
	if item := controlstore.RelayMilestone(); t.Role == controlstore.RoleRelay && !serving.Serves(item) {
		return fmt.Errorf("join: the regional relay, which the token is for, is %s", item.Tag())
	}
	return nil
}

// mintable says whether the token that o describes may be minted now, and returns
// what the token then holds of its role and its Clusters.
func (j *Joiner) mintable(o MintOptions) (controlstore.Role, []string, error) {
	role := joins(o.Role)
	switch role {
	case controlstore.RoleReplica:
		if len(o.Clusters) > 0 {
			return "", nil, errcode.Errorf(codeInvalid, "clusters go with role %s alone", controlstore.RoleRelay)
		}
		if j.noReplicas {
			return "", nil, ErrPostgres
		}
		return "", nil, nil
	case controlstore.RoleRelay:
	default:
		return "", nil, errcode.Errorf(codeInvalid, "role %q is not %s or %s", role, controlstore.RoleReplica, controlstore.RoleRelay)
	}
	if j.ask == nil {
		return "", nil, errcode.Errorf(codeInvalid, "role %s is %s", role, controlstore.RelayMilestone().Tag())
	}
	if err := controlstore.CheckRelayClusters(o.Clusters); err != nil {
		return "", nil, errcode.Errorf(codeInvalid, "clusters: %v", err)
	}
	var refusal error
	if err := j.store.View(func(v controlstore.View) { refusal = relayRefusal(v, o) }); err != nil {
		return "", nil, err
	}
	if refusal != nil {
		return "", nil, refusal
	}
	return role, slices.Sorted(slices.Values(o.Clusters)), nil
}

// relayRefusal says why the deployment takes no relay now that o describes: one
// of its Clusters is not defined, there are as many relays as there may be, or
// the version is one in which a leader may know no relay.
func relayRefusal(v controlstore.View, o MintOptions) error {
	if version, _ := v.Version(); !version.HasRelays() {
		return errcode.Errorf(codeInvalid, "role %s needs Control Store version %s, and this deployment has %s: finalize the upgrade first",
			controlstore.RoleRelay, controlstore.RelaysSince(), version)
	}
	if o.Defined != nil {
		for _, c := range o.Clusters {
			if err := o.Defined(v, c); err != nil {
				return err
			}
		}
	}
	if len(v.RelayIDs()) >= controlstore.MaxRelays {
		return ErrFull
	}
	return nil
}

// passedOn is the join of a relay on its way to the leader.
type passedOn struct {
	Request request `json:"request"`
	// Source is the client address that the other replica saw.
	Source string `json:"source"`
}

// passOn has the leader redeem the token of a relay. The answer never names the
// leader: the relay may reach the deployment at one address alone, which leads to
// any replica.
func (j *Joiner) passOn(ctx context.Context, req request, source string) answer {
	payload, err := json.Marshal(passedOn{Request: req, Source: source})
	if err != nil {
		return unable(err)
	}
	out, err := j.ask(ctx, StatusRelayJoin, payload)
	if err != nil {
		return answer{Code: CodeNoLeader, Detail: fmt.Sprintf("the replica that answered does not lead, and had no answer from the leader: %v", err)}
	}
	var a answer
	if err := json.Unmarshal(out, &a); err != nil {
		return unable(fmt.Errorf("the answer of the leader: %w", err))
	}
	return a
}

// PassedOn answers, on the leader, a join that another replica passed on.
func (j *Joiner) PassedOn(ctx context.Context, from controlstore.PeerIdentity, payload json.RawMessage) (json.RawMessage, error) {
	if from.Role != controlstore.RoleReplica {
		return nil, errcode.Errorf(CodeRefused, "a %s passes no join on", from.Role)
	}
	var p passedOn
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, errcode.Errorf(CodeRefused, "a malformed join: %v", err)
	}
	t, err := ParseToken(p.Request.Token)
	if err != nil || t.Role != controlstore.RoleRelay || j.ask == nil {
		return json.Marshal(refused(tokenRefused))
	}
	return json.Marshal(j.redeem(ctx, t, p.Request, p.Source))
}

// takeRelay takes a relay in, for the Clusters that the token's record names.
// It is no member and not a pending one either, and several relays may advertise
// the same address, the one that their Nodes dial.
func (j *Joiner) takeRelay(ctx context.Context, r redemption, clusters []string) answer {
	select {
	case j.slot <- struct{}{}:
		defer func() { <-j.slot }()
	case <-ctx.Done():
		return unable(ctx.Err())
	}
	full := false
	if err := j.store.View(func(v controlstore.View) { full = len(v.RelayIDs()) >= controlstore.MaxRelays }); err != nil {
		return unable(err)
	}
	if full {
		return refused(ErrFull.Error())
	}
	leaf, err := j.issuer.IssueRelay(r.csr, string(r.id))
	if err != nil {
		return refused(err.Error())
	}
	record, err := controlstore.Relay{ServerID: r.id, Address: r.advertise, Clusters: clusters, JoinedAt: j.clk.Now().UTC()}.Record()
	if err != nil {
		return unable(err)
	}
	target := fmt.Sprintf("relay %s at %s for %s", r.id, r.advertise, controlstore.ClusterNames(clusters))
	return j.commit(ctx, r, leaf, target, record)
}

// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/big"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// relayIdentity makes dir the data directory of the relay serverID, as a join
// leaves it.
func relayIdentity(dir replicadir.Dir, peer, advertise string) error {
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		return err
	}
	key, err := dir.EnsureKey(replicadir.Peer)
	if err != nil {
		return err
	}
	uri, err := controlstore.PeerURI(controlstore.RoleRelay, controlstore.ServerID(serverID))
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), URIs: []*url.URL{uri}, NotBefore: ca.Cert.NotBefore, NotAfter: ca.Cert.NotAfter}
	leaf, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, key.Public(), ca.Key)
	if err != nil {
		return err
	}
	return errors.Join(dir.WriteChain(replicadir.Peer, [][]byte{leaf, ca.Cert.Raw}), dir.WritePeerCA(ca.Cert), dir.SetJoinPeer(peer), dir.Init(serverID, advertise))
}

// newRelayPod returns the pod r1-control-0 of a relay whose process
// configuration is cfg. It has none of what a replica's pod alone gets.
func newRelayPod(t *testing.T, cfg string) *pod {
	t.Helper()
	p := newPod(t, "r1-control-0")
	p.marker = ""
	p.env[envAdvertise] = relayName
	delete(p.env, envPodIPs)
	p.write(p.config, cfg)
	p.lookup = func(host string) ([]netip.Addr, error) {
		t.Errorf("the pod of a relay looked up %q", host)
		return nil, errors.New("no lookup")
	}
	return p
}

// relayVolume and relayJoin start the init containers of a relay's pod.
func (p *pod) relayVolume() *command {
	return start(p.t, p.environment(), "volume", "--role=relay", "--state", p.state, "--termination-log", p.message)
}

func (p *pod) relayJoin(env environment) *command {
	return start(p.t, env, "join", "--role=relay", "--tokens", p.tokens, "--state", p.state, "--termination-log", p.message)
}

// files returns the files below root with their content.
func files(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[path] = "a directory"
			return nil
		}
		b, err := os.ReadFile(path) //nolint:gosec // the test's own directory.
		out[path] = string(b)
		return err
	}); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return out
}

// TestVolumeOfARelay: a volume that a relay joined with serves, and the report
// names that relay. Any other waits for a join token, at ordinal 0 as well,
// since the deployment is the home Region's. The pod looks for no other one, and
// has no key for 8090, which a relay does not serve.
func TestVolumeOfARelay(t *testing.T) {
	for name, tc := range map[string]struct {
		make func(t *testing.T, dir replicadir.Dir)
		want string
	}{
		"an empty volume":                          {func(*testing.T, replicadir.Dir) {}, `{"outcome":"join"}`},
		"a join that stopped before its server ID": {func(t *testing.T, dir replicadir.Dir) { identity(t, dir, false, true, false, true) }, `{"outcome":"join"}`},
		"a relay": {func(t *testing.T, dir replicadir.Dir) {
			if err := relayIdentity(dir, leaderAddress, relayName); err != nil {
				t.Fatal(err)
			}
		}, `{"outcome":"serve","serverId":"` + serverID + `"}`},
	} {
		t.Run(name, func(t *testing.T) {
			p := newRelayPod(t, `{"relay":{"peers":["control.shop.example:8092"]}}`)
			tc.make(t, replicadir.Dir{Root: p.data})
			before := files(t, p.data)
			c := p.relayVolume()
			c.ends(ExitOK)
			if got := p.report(&volumeReport{}); got != tc.want {
				t.Errorf("the report is %s, want %s", got, tc.want)
			}
			b, err := os.ReadFile(filepath.Join(p.state, outcomeFile))
			if err != nil || !strings.Contains(tc.want, `"outcome":"`+strings.TrimSpace(string(b))+`"`) {
				t.Errorf("join reads the outcome %q, %v", b, err)
			}
			if got := files(t, p.data); !maps.Equal(got, before) {
				t.Errorf("volume changed the data directory: %d files, before %d", len(got), len(before))
			}
			if got := p.dials(); len(got) != 0 {
				t.Errorf("the pod dialed %q", got)
			}
		})
	}
}

// TestVolumeOfARelayWaitsForFiles: a relay waits for the files of telemetry
// alone, which its start reads, and never for those of registries or service
// accounts.
func TestVolumeOfARelayWaitsForFiles(t *testing.T) {
	p := newRelayPod(t, "{}")
	p.write(p.config, fmt.Sprintf(`{"telemetry":{"traces":{"caFile":"%[1]s/otel.crt"}},"registries":[{"passwordFile":"%[1]s/password"}],"enrollment":{"serviceAccounts":[{"caFile":"%[1]s/sa.crt"}]}}`, p.files))
	c := p.relayVolume()
	asleep(t, p.clk, pollInterval)
	c.logs(filepath.Join(p.files, "otel.crt"))
	p.write(filepath.Join(p.files, "otel.crt"), "x")
	p.clk.Advance(pollInterval)
	c.ends(ExitOK)
	for _, f := range []string{"password", "sa.crt"} {
		if strings.Contains(c.stdout.String(), f) {
			t.Errorf("the pod waited for %s:\n%s", f, c.stdout)
		}
	}
}

// TestVolumeOfTheOtherRole: a volume that was joined with the other role ends
// the pod, before it waits for any file, with a message that names both roles,
// the claim and what to do. Nothing on the volume changes, and join gets no
// outcome.
func TestVolumeOfTheOtherRole(t *testing.T) {
	const (
		toReplica = "the volume of this pod, the claim data-r1-control-0, belongs to a replica, and control.role is relay: set control.role back to replica, " +
			"or give up the replica with everything its volume holds and delete the claim data-r1-control-0 and then the pod, which gets an empty volume"
		toRelay = "the volume of this pod, the claim data-r1-control-0, belongs to a relay, and control.role is replica: set control.role back to relay, " +
			"or delete the claim data-r1-control-0 and then the pod, which gets an empty volume"
	)
	place := func(t *testing.T, root string, path ...string) {
		t.Helper()
		file := filepath.Join(append([]string{root}, path...)...)
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		runs role
		make func(t *testing.T, dir replicadir.Dir)
		want string
	}{
		"a replica that joined":          {roleRelay, func(t *testing.T, dir replicadir.Dir) { identity(t, dir, true, true, false, true) }, toReplica},
		"a replica with a Control Store": {roleRelay, func(t *testing.T, dir replicadir.Dir) { identity(t, dir, true, true, true, false) }, toReplica},
		"a restored Control Store":       {roleRelay, func(t *testing.T, dir replicadir.Dir) { identity(t, dir, true, false, true, false) }, toReplica},
		"a replica on PostgreSQL":        {roleRelay, func(t *testing.T, dir replicadir.Dir) { place(t, dir.Root, "postgres", "applied.json") }, toReplica},
		"a restore that is not complete": {roleRelay, func(t *testing.T, dir replicadir.Dir) { place(t, dir.Root, replicadir.PreparedKeyFile) }, toReplica},
		"a relay in the pod of a replica": {roleReplica, func(t *testing.T, dir replicadir.Dir) {
			if err := relayIdentity(dir, leaderAddress, relayName); err != nil {
				t.Fatal(err)
			}
		}, toRelay},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPod(t, "r1-control-0")
			p.write(p.config, `{"keyEncryptionKeyFile":"/absent/kek","telemetry":{"traces":{"caFile":"/absent/ca.crt"}}}`)
			tc.make(t, replicadir.Dir{Root: p.data})
			before := files(t, p.data)
			c := p.volume
			if tc.runs == roleRelay {
				c = p.relayVolume
			}
			run := c()
			run.ends(ExitFailure)
			var got joinReport
			if p.report(&got); got.Error != tc.want {
				t.Errorf("the termination message is\n%q, want\n%q", got.Error, tc.want)
			}
			if !strings.Contains(run.stdout.String(), tc.want) {
				t.Errorf("the log does not say it:\n%s", run.stdout)
			}
			if after := files(t, p.data); !maps.Equal(after, before) || len(before) == 0 {
				t.Errorf("the data directory changed: %q, before %q", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
			}
			if _, err := os.Stat(filepath.Join(p.state, outcomeFile)); err == nil {
				t.Error("join got an outcome")
			}
		})
	}
}

// TestVolumeOfARelayUnreadable: a data directory that cannot be read ends a
// relay's pod, which would otherwise wait for a token that helps nothing.
func TestVolumeOfARelayUnreadable(t *testing.T) {
	p := newRelayPod(t, "{}")
	if err := relayIdentity(replicadir.Dir{Root: p.data}, leaderAddress, relayName); err != nil {
		t.Fatal(err)
	}
	p.write(filepath.Join(p.data, replicadir.ServerIDFile), "x")
	p.relayVolume().ends(ExitFailure)
	var got joinReport
	if p.report(&got); !strings.Contains(got.Error, replicadir.ServerIDFile) {
		t.Errorf("the termination message is %q", got.Error)
	}
}

// dialed is one try of a relay's join: the token, the peer and the address that
// the relay advertises.
type dialed struct{ token, peer, advertise string }

// redeems returns the pod's environment in which answer, which gets each try,
// says how a peer answers: nil joins the pod as the relay serverID.
func (p *pod) redeems(tries *[]dialed, answer func(dialed) error) environment {
	env := p.environment()
	env.redeem = func(_ context.Context, dir replicadir.Dir, token, peer, advertise string) (join.Result, error) {
		try := dialed{token, peer, advertise}
		p.set(func() { *tries = append(*tries, try) })
		if err := answer(try); err != nil {
			return join.Result{}, err
		}
		return join.Result{ServerID: serverID, Peer: peer}, relayIdentity(dir, peer, advertise)
	}
	return env
}

// waitingRelay returns the pod of a relay of Clusters whose volume is empty.
func waitingRelay(t *testing.T, cfg string) *pod {
	t.Helper()
	p := newRelayPod(t, cfg)
	p.write(filepath.Join(p.state, outcomeFile), outcomeJoin+"\n")
	return p
}

// TestJoinOfARelay: a relay redeems its token at the addresses of relay.peers in
// turn, past one that does not answer, and never at the peer that the token
// names, which is an address within the home Region. The termination message
// names the relay, also of a container that runs again after the join.
func TestJoinOfARelay(t *testing.T) {
	p := waitingRelay(t, `{"relay":{"peers":["control-a.shop.example:8092","control-b.shop.example:8092","control-c.shop.example:8092"],"clusters":["prod-eu"]}}`)
	token := joinToken(1, epoch().Add(time.Hour), "prod-eu", "prod-us")
	p.give(joinRecord{Token: token, PodUID: "uid-r1-control-0", Expires: epoch().Add(time.Hour)})
	var tries []dialed
	env := p.redeems(&tries, func(d dialed) error {
		if strings.HasPrefix(d.peer, "control-a") {
			return refusedDial()
		}
		return nil
	})
	c := p.relayJoin(env)
	c.ends(ExitOK)
	want := []dialed{{token, "control-a.shop.example:8092", relayName}, {token, "control-b.shop.example:8092", relayName}}
	if !slices.Equal(tries, want) {
		t.Errorf("the relay tried %+v, want %+v", tries, want)
	}
	report := `{"serverId":"` + serverID + `"}`
	if got := p.report(&joinReport{}); got != report {
		t.Errorf("the termination message is %s, want %s", got, report)
	}
	if strings.Contains(c.stdout.String(), token) {
		t.Errorf("the log holds the token:\n%s", c.stdout)
	}
	p.write(p.message, "")
	p.relayJoin(env).ends(ExitOK)
	if got := p.report(&joinReport{}); got != report || len(tries) != len(want) {
		t.Errorf("a run after the join reports %s and made %d tries, want %s and none", got, len(tries)-len(want), report)
	}
}

// TestJoinOfARelayServes: a pod whose volume holds a relay joins nothing.
func TestJoinOfARelayServes(t *testing.T) {
	p := newRelayPod(t, "{}")
	p.write(filepath.Join(p.state, outcomeFile), outcomeServe+"\n")
	var tries []dialed
	p.relayJoin(p.redeems(&tries, func(dialed) error { return nil })).ends(ExitOK)
	if len(tries) != 0 {
		t.Errorf("it tried %+v", tries)
	}
}

// TestJoinOfARelayRetries: while no peer takes the join the relay goes through
// all of them again with the same token, after the delays of a replica's join.
func TestJoinOfARelayRetries(t *testing.T) {
	p := waitingRelay(t, `{"relay":{"peers":["control-a.shop.example:8092","control-b.shop.example:8092"]}}`)
	p.give(joinRecord{Token: joinToken(1, epoch().Add(time.Hour), "prod-eu")})
	var tries []dialed
	rounds := []time.Duration{1, 2, 4, 8, 16, 30, 30}
	c := p.relayJoin(p.redeems(&tries, func(d dialed) error {
		if len(tries) <= 2*len(rounds) {
			return errcode.Errorf(join.CodeNoLeader, "join: %s has no leader", d.peer)
		}
		return nil
	}))
	for i, d := range rounds {
		asleep(t, p.clk, d*time.Second)
		p.set(func() {
			if len(tries) != 2*(i+1) {
				t.Errorf("%d tries after round %d, want each peer once a round", len(tries), i+1)
			}
		})
		p.clk.Advance(d * time.Second)
	}
	c.ends(ExitOK)
	for _, peer := range []string{"control-a", "control-b"} {
		if !strings.Contains(c.stdout.String(), peer+".shop.example:8092 has no leader") {
			t.Errorf("the log does not say what %s answered:\n%s", peer, c.stdout)
		}
	}
}

// TestJoinOfARelayRefused: a refusal of one peer is the leader's: the relay asks
// no other, and its message names the token by its hash, as a replica's does.
func TestJoinOfARelayRefused(t *testing.T) {
	p := waitingRelay(t, `{"relay":{"peers":["control-a.shop.example:8092","control-b.shop.example:8092"]}}`)
	token := joinToken(1, epoch().Add(time.Hour), "prod-eu")
	p.give(joinRecord{Token: token})
	var tries []dialed
	env := p.redeems(&tries, func(dialed) error { return errcode.Errorf(join.CodeRefused, "join: the token is used") })
	p.relayJoin(env).ends(ExitFailure)
	var got joinReport
	if text := p.report(&got); got.Refused != fingerprint([]byte(token)) || got.ServerID != "" || strings.Contains(text, token) {
		t.Errorf("the termination message is %s", text)
	}
	if len(tries) != 1 {
		t.Errorf("the relay tried %+v, want the one peer that refused", tries)
	}
	c := p.relayJoin(env)
	asleep(t, p.clk, pollInterval)
	c.logs("the leader refused the join Secret's token")
	if len(tries) != 1 {
		t.Error("the refused token was tried again")
	}
}

// TestJoinTokenOfTheOtherRole: a token makes the volume that of its role, so a
// pod waits for one of its own. A relay also waits for one that names each
// Cluster of relay.clusters, and for a peer to join at, both of which a change
// of the process configuration can mend while it waits.
func TestJoinTokenOfTheOtherRole(t *testing.T) {
	const peers = `"peers":["control-a.shop.example:8092"]`
	hour := epoch().Add(time.Hour)
	for name, tc := range map[string]struct {
		cfg, token string
		why        string
		mend       func(p *pod)
	}{
		"a replica's token": {
			`{"relay":{` + peers + `}}`, joinToken(1, hour), "the join Secret's token admits a replica, and this pod runs a relay",
			func(p *pod) { p.give(joinRecord{Token: joinToken(2, hour, "prod-eu")}) },
		},
		"a token that lacks a Cluster": {
			`{"relay":{` + peers + `,"clusters":["prod-eu","prod-us"]}}`, joinToken(1, hour, "prod-eu"), "the join Secret's token does not name the Cluster prod-us of relay.clusters",
			func(p *pod) { p.write(p.config, `{"relay":{`+peers+`,"clusters":["prod-eu"]}}`) },
		},
		"no peer": {
			`{"relay":{"clusters":["prod-eu"]}}`, joinToken(1, hour, "prod-eu"), "relay.peers of the process configuration names no replica to join at",
			func(p *pod) { p.write(p.config, `{"relay":{`+peers+`}}`) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := waitingRelay(t, tc.cfg)
			p.give(joinRecord{Token: tc.token})
			var tries []dialed
			c := p.relayJoin(p.redeems(&tries, func(dialed) error { return nil }))
			asleep(t, p.clk, pollInterval)
			c.logs(tc.why)
			p.set(func() {
				if len(tries) != 0 {
					t.Errorf("the relay tried %+v", tries)
				}
			})
			tc.mend(p)
			p.clk.Advance(pollInterval)
			c.ends(ExitOK)
			if len(tries) != 1 {
				t.Errorf("the relay tried %+v, want one peer", tries)
			}
		})
	}
	p, l := newJoiningPod(t)
	p.give(joinRecord{Token: joinToken(1, hour, "prod-eu")})
	c := p.join()
	asleep(t, p.clk, pollInterval)
	c.logs("the join Secret's token admits a relay, and this pod runs a replica")
	p.give(joinRecord{Token: l.mint()})
	p.clk.Advance(pollInterval)
	c.ends(ExitOK)
	p.joined()
}

// TestJoinByHand: a relay and a replica join with a token that the operator put
// into the Secret as it came: the answer of the REST API, or the token alone.
func TestJoinByHand(t *testing.T) {
	for name, form := range map[string]string{"the token alone": "%s\n", "the answer of the REST API": `{"token":"%s","peer":"x:8092","expires":"2027-01-01T01:00:00Z"}`} {
		t.Run(name, func(t *testing.T) {
			p := waitingRelay(t, `{"relay":{"peers":["control-a.shop.example:8092"],"clusters":["prod-eu"]}}`)
			p.write(filepath.Join(p.tokens, "r1-control-0"), fmt.Sprintf(form, joinToken(1, epoch().Add(time.Hour), "prod-eu")))
			var tries []dialed
			p.relayJoin(p.redeems(&tries, func(dialed) error { return nil })).ends(ExitOK)
			if len(tries) != 1 {
				t.Errorf("the relay tried %+v, want one peer", tries)
			}
			r, l := newJoiningPod(t)
			r.write(filepath.Join(r.tokens, "control-1"), fmt.Sprintf(form, l.mint()))
			r.join().ends(ExitOK)
			r.joined()
		})
	}
}

// TestJoinOfARelayDirectory: a failure of the data directory ends a relay's join
// at once and asks no other peer.
func TestJoinOfARelayDirectory(t *testing.T) {
	p := waitingRelay(t, `{"relay":{"peers":["control-a.shop.example:8092","control-b.shop.example:8092"]}}`)
	p.give(joinRecord{Token: joinToken(1, epoch().Add(time.Hour), "prod-eu")})
	var tries []dialed
	p.relayJoin(p.redeems(&tries, func(dialed) error { return &fs.PathError{Op: "write", Path: "peer", Err: fs.ErrPermission} })).ends(ExitFailure)
	if len(tries) != 1 {
		t.Errorf("the relay tried %+v, want the one that failed", tries)
	}
}

// TestReadToken: what the helper reads of a join token, of which one without a
// role is a replica's, and what is none.
func TestReadToken(t *testing.T) {
	hour := epoch().Add(time.Hour)
	got, err := readToken(" " + joinToken(1, hour, "prod-eu", "prod-us") + "\n")
	if err != nil || got.Role != roleRelay || !slices.Equal(got.Clusters, []string{"prod-eu", "prod-us"}) || !got.Expires.Equal(hour) {
		t.Errorf("a relay's token = %+v, %v", got, err)
	}
	if got.lacks([]string{"prod-us", "prod-eu"}) != "" || got.lacks([]string{"prod-eu", "prod-apac"}) != "prod-apac" || got.lacks(nil) != "" {
		t.Errorf("the token's Clusters are %q", got.Clusters)
	}
	if got, err := readToken(joinToken(1, hour)); err != nil || got.Role != roleReplica {
		t.Errorf("a token without a role = %+v, %v; want a replica's", got, err)
	}
	encode := func(content string) string {
		return join.TokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(content))
	}
	for name, token := range map[string]string{
		"nothing": "", "another credential": "rzapi1.x", "no base64url": join.TokenPrefix + "?", "no JSON": encode("x"),
		"no expiry": encode(`{"role":"relay","clusters":["prod-eu"]}`), "another role": encode(`{"role":"root","expires":"2027-01-01T01:00:00Z"}`),
	} {
		if got, err := readToken(token); err == nil {
			t.Errorf("%s: readToken = %+v, want an error", name, got)
		}
	}
}

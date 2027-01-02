// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	"github.com/ravindu-rev/ruralz/internal/gateway/handover"
	"github.com/ravindu-rev/ruralz/internal/gateway/nodecount"
	"github.com/ravindu-rev/ruralz/internal/gateway/reload"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/session"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// controlMode holds the parts only a Control-mode Node has
// (docs/architecture/04-control-plane-and-gitops.md "Control Stream").
type controlMode struct {
	// identity is the Node's certificate and trust, which identity/ keeps.
	identity *enrollment.Store
	// addresses are the addresses RURALZ_CONFIG names and which of them the
	// Node uses, for the Control Stream, its Enrollment and the Plugin pull
	// relay.
	addresses *session.Addresses
	// transport returns a transport to any of them under the Node's identity.
	transport func() *http.Transport
	// count is the Node count Ruralz Control publishes.
	count *nodecount.Count
	// rollouts counts the requests each Heartbeat reports per Rollout.
	rollouts *rollout.Tracker
	// levels is the highest schema level the Node serves per apiVersion.
	levels map[string]uint32
	// session is the Node's end of the Control Stream, its configuration
	// source.
	session *session.Session
}

// buildControl builds what a Control-mode Node's other parts need of it:
// the identity of its data directory, the clients of Ruralz Control and the
// published Node count. A Node that holds no identity and has no Enrollment
// token file to get one with refuses start, exit 2: it could never be
// configured. So does one with a second address in a build that does not
// serve it.
func (n *node) buildControl(ctx context.Context) *refusal {
	if i := secondAddress(); len(n.s.ControlAddresses) > 1 && !n.serves(i) {
		return &refusal{code: ExitUsage, err: &setting.Error{
			Setting: setting.EnvConfig, Err: fmt.Errorf("a second ruralz-control:// address is %s and not in this build", i.Tag()),
		}}
	}
	ctx = context.WithoutCancel(ctx) // for the identity's changes, past the start.
	clk, rt := n.clk, n.rt
	c := &controlMode{rollouts: rollout.New(rt.Meter().Stripes()), levels: n.schemaLevels()}
	var err error
	c.count, err = nodecount.New(nodecount.Config{Dir: n.dir, Lock: n.lock.Held, Clock: clk, Logger: rt.Logger(componentNodeCount)})
	if err != nil {
		return fail("node count: %w", err)
	}
	n.control = c
	c.identity, err = enrollment.NewStore(enrollment.Config{
		Dir: n.dir, Lock: n.lock.Held, Clock: clk, Logger: rt.Logger(componentEnrollment),
		Changed: func(before, now *enrollment.Identity) { n.identityChanged(ctx, before, now) },
	})
	if err != nil {
		return refuse("%s: %w", setting.EnvDataDir, err)
	}
	if c.identity.Current() == nil && n.s.EnrollmentTokenFile == "" {
		return &refusal{code: ExitUsage, err: &setting.Error{Setting: setting.EnvEnrollmentTokenFile, Err: setting.ErrNoIdentity}}
	}
	// The addresses are process configuration, so the dial does not go
	// through the egress guard, which rules what a Bundle names.
	list := make([]session.Address, len(n.s.ControlAddresses))
	for i, address := range n.s.ControlAddresses {
		client, err := controlstream.NewClient(controlstream.ClientOptions{
			Address: address, ServerCAs: c.identity.ServerCAs, Certificate: c.identity.Certificate, Cluster: c.identity.Cluster, Clock: clk,
		})
		if err != nil {
			return refuse("%s: %w", setting.EnvConfig, err)
		}
		list[i] = session.Address{HostPort: address, Client: client}
		c.transport = client.Transport
	}
	c.addresses, err = session.NewAddresses(session.AddressesConfig{
		List: list, Enrolled: func() bool { return c.identity.Current() != nil },
		Clock: clk, Rand: n.jitter(), Logger: rt.Logger(componentControlStream),
	})
	if err != nil {
		return fail("the addresses of Ruralz Control: %w", err)
	}
	return nil
}

// secondAddress is the roadmap item of a second ruralz-control:// address.
func secondAddress() milestone.Item {
	return milestone.Item{Milestone: 4, Track: milestone.MultiRegion}
}

// serves reports whether this build, or in a test the process, serves i.
func (n *node) serves(i milestone.Item) bool {
	if s := n.p.serving; s != nil {
		return s.Serves(i)
	}
	return milestone.Current().Serves(i)
}

// jitter returns the source of random waits toward Ruralz Control, nil for the
// default.
func (n *node) jitter() func() float64 {
	if n.p.rand == nil {
		return nil
	}
	return rand.New(n.p.rand).Float64 //nolint:gosec // G404: jitter, not a secret.
}

// buildSession builds the Node's end of the Control Stream, which enrolls
// it, delivers its Revisions and reports on it, with its two metrics.
func (n *node) buildSession() (*session.Session, error) {
	c, clk, rt := n.control, n.clk, n.rt
	meter := rt.Meter()
	var creds enrollment.CredentialSource
	if n.s.EnrollmentTokenFile != "" {
		creds = enrollment.TokenFile{Path: n.s.EnrollmentTokenFile}
	}
	enroller, err := enrollment.NewEnroller(enrollment.EnrollerConfig{
		Store: c.identity, Credentials: creds, Dial: n.dialEnroll, Version: n.version, SchemaLevels: c.levels,
		Clock: clk, Logger: rt.Logger(componentEnrollment),
	})
	if err != nil {
		return nil, err
	}
	var m session.Metrics
	if m.Reconnected, err = meter.Counter(catalog.NodeControlStreamReconnectsTotal, "success"); err != nil {
		return nil, err
	}
	if m.Failed, err = meter.Counter(catalog.NodeControlStreamReconnectsTotal, "failure"); err != nil {
		return nil, err
	}
	s, err := session.New(session.Config{
		Addresses: c.addresses, Store: c.identity, Enroller: enroller, Ready: n.tracker.Ready, Rollouts: c.rollouts,
		Count: c.count.Publish, Revocations: n.feed, Version: n.version, SchemaLevels: c.levels, MaxContent: n.pipe.Limits().MaxSourceBytes,
		Status: rt, Metrics: m, Clock: clk, Rand: n.jitter(), Logger: rt.Logger(componentControlStream),
	})
	if err != nil {
		return nil, err
	}
	if err := meter.GaugeFunc(catalog.NodeDetachedSeconds, nil, s.DetachedSeconds); err != nil {
		return nil, err
	}
	return s, nil
}

// dialEnroll returns the client of one Enrollment at the address the Node
// uses, which trusts the server CA its credential names alone, and a regional
// relay only for the Cluster that it names, and presents no certificate.
func (n *node) dialEnroll(cred enrollment.Credential) (enrollment.Caller, error) {
	return n.control.addresses.Caller(func(address string) (enrollment.Caller, error) {
		c, err := controlstream.NewClient(controlstream.ClientOptions{
			Address: address, ServerCAs: func() []string { return []string{cred.ServerCA} }, Cluster: func() string { return cred.Cluster }, Clock: n.clk,
		})
		if err != nil {
			return nil, err
		}
		return c, nil
	}), nil
}

// reloadControl returns what the activation loader needs of Control mode,
// nil in file mode.
func (n *node) reloadControl() *reload.Control {
	c := n.control
	if c == nil {
		return nil
	}
	return &reload.Control{Verify: c.identity.VerifyStored, Rollouts: c.rollouts, Mismatch: c.session.Mismatch}
}

// serveControl serves the Control Stream until the Node stops. The session
// ends earlier, with the Drain; the part does not, so its return always
// means that it failed.
func (n *node) serveControl(ctx context.Context) error {
	if err := n.control.session.Serve(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

// enrolled returns the identity of a Control-mode Node, nil before its
// first Enrollment and in file mode.
func (n *node) enrolled() *enrollment.Identity {
	if n.control == nil || n.control.identity == nil {
		return nil
	}
	return n.control.identity.Current()
}

// id returns the Node's node.id: a Control-mode Node's identity names it
// once the Node has one, since a re-enrollment takes a new one.
func (n *node) id() ulid.ULID {
	if cur := n.enrolled(); cur != nil {
		return cur.NodeID
	}
	return n.nodeID
}

// environment returns the name of the Node's Environment, "" for a Node
// without one: a Control-mode Node's identity names it, a file-mode Node's
// trust policy file.
func (n *node) environment() string {
	if cur := n.enrolled(); cur != nil {
		return cur.Environment
	}
	if p := n.s.TrustPolicy; p != nil {
		return p.Environment
	}
	return ""
}

// identityChanged makes the Node's parts follow its identity: an Enrollment
// names its node.id, Cluster and Environment in its telemetry, its node.id
// in holder.json and its Cluster to the Node count and the revocation feed,
// and an anchor set brings the Plugin trust policy and the keys that the
// feed's entries verify with. It runs under the identity store's write
// lock, for every accepted delivery too, so it acts on what changed alone.
func (n *node) identityChanged(ctx context.Context, before, now *enrollment.Identity) {
	if now == nil {
		n.trustPlugins(ctx, nil)
		return
	}
	was := n.nodeID
	if before != nil {
		was = before.NodeID
	}
	if before == nil || was != now.NodeID || before.Cluster != now.Cluster || before.Environment != now.Environment {
		id := telemetry.Identity{NodeID: now.NodeID.String(), Cluster: now.Cluster, Environment: now.Environment}
		if err := n.rt.SetIdentity(ctx, id); err != nil && !errors.Is(err, telemetry.ErrClosed) {
			n.log.ErrorContext(ctx, "telemetry cannot name the enrolled Node", catalog.KeyError, err.Error())
		}
		n.control.count.Enrolled(now.Cluster)
	}
	if was != now.NodeID {
		n.recordHolder(ctx, now.NodeID)
	}
	if n.feed != nil {
		n.feed.Bind(ctx, now.Cluster, now.Keys())
	}
	if before == nil || !bytes.Equal(before.AnchorSet().PluginTrustPolicy, now.AnchorSet().PluginTrustPolicy) {
		n.trustPlugins(ctx, now)
	}
}

// recordHolder writes holder.json again under another node.id, while this
// process holds the data-directory lock.
func (n *node) recordHolder(ctx context.Context, id ulid.ULID) {
	nl := n.lock.Held()
	if nl == nil {
		return
	}
	rec, err := nodedir.NewHolder(id, n.version)
	if err != nil {
		n.log.WarnContext(ctx, "holder.json record incomplete", catalog.KeyError, err.Error())
	}
	if err := nl.WriteHolder(rec); err != nil && !errors.Is(err, nodedir.ErrReleased) {
		n.log.WarnContext(ctx, "holder.json still names the former node.id", catalog.KeyError, err.Error())
	}
}

// trustPlugins puts the Plugin trust policy of id's anchor set in force for
// every Plugin and policy artifact, from the next activation on
// (docs/architecture/08-security-and-identity.md "Signed Revisions and
// Plugin artifacts"): without an identity, or without the member, no
// signature is trusted. A policy the Node cannot use refuses every artifact
// until the next anchor set.
func (n *node) trustPlugins(ctx context.Context, id *enrollment.Identity) {
	if n.artifacts == nil {
		return
	}
	var raw json.RawMessage
	if id != nil {
		raw = id.AnchorSet().PluginTrustPolicy
	}
	policy, err := signing.ParsePluginTrustPolicy(raw)
	if err != nil {
		policy = signing.Policy{Mode: signing.ModeEnforce}
	}
	v, verr := n.pluginVerifier(ctx, policy)
	if err = errors.Join(err, verr); err != nil {
		n.log.ErrorContext(ctx, "the anchor set's Plugin trust policy cannot be used: every Plugin and policy artifact is refused until the next anchor set",
			catalog.KeyError, err.Error())
		n.artifacts.Distrust(err)
		return
	}
	n.artifacts.SetVerifier(v)
}

// handedCount returns the Node count a handover's successor takes over,
// nil without one.
func (n *node) handedCount() *handover.NodeCount {
	p, ok := n.control.count.Current()
	if !ok {
		return nil
	}
	return &handover.NodeCount{Count: p.Nodes, Stale: p.Stale}
}

// adoptCount takes the Node count of the lock holder this process succeeds.
func (n *node) adoptCount(c handover.NodeCount) { n.control.count.Adopt(c.Count, c.Stale) }

// handedAbsence returns what a handover's successor takes over while the first
// address of RURALZ_CONFIG does not serve the Node, nil while it does.
func (n *node) handedAbsence() *handover.ControlAbsence {
	x, ok := n.control.addresses.Absence()
	if !ok {
		return nil
	}
	return &handover.ControlAbsence{Address: x.Address, Seconds: int64(x.For / time.Second), Second: x.Second}
}

// adoptAbsence goes on with the absence that the lock holder this process
// succeeds found.
func (n *node) adoptAbsence(x handover.ControlAbsence) {
	n.control.addresses.Adopt(session.Absence{Address: x.Address, For: time.Duration(x.Seconds) * time.Second, Second: x.Second})
}

// schemaLevels returns the highest schema level this Node serves per
// apiVersion, which Hello and EnrollRequest report.
func (n *node) schemaLevels() map[string]uint32 {
	out := map[string]uint32{}
	for v, l := range n.pipe.Levels() {
		out[v] = uint32(l) //nolint:gosec // G115: a schema level counts the releases that changed a schema.
	}
	return out
}

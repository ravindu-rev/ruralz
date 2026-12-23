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

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	"github.com/ravindu-rev/ruralz/internal/gateway/handover"
	"github.com/ravindu-rev/ruralz/internal/gateway/nodecount"
	"github.com/ravindu-rev/ruralz/internal/gateway/reload"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/session"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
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
	// client dials the address RURALZ_CONFIG names, for the Control Stream
	// and the Plugin pull relay.
	client *controlstream.Client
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
// the identity of its data directory, the client of Ruralz Control and the
// published Node count. A Node that holds no identity and has no Enrollment
// token file to get one with refuses start, exit 2: it could never be
// configured.
func (n *node) buildControl(ctx context.Context) *refusal {
	ctx = context.WithoutCancel(ctx) // for the identity's changes, past the start.
	clk, rt := n.clk, n.rt
	c := &controlMode{rollouts: rollout.New(rt.Meter().Stripes())}
	var err error
	if c.levels, err = schemaLevels(); err != nil {
		return fail("schema levels: %w", err)
	}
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
	// The address is process configuration, so the dial does not go through
	// the egress guard, which rules what a Bundle names.
	c.client, err = controlstream.NewClient(controlstream.ClientOptions{
		Address: n.s.ControlAddress, ServerCAs: c.identity.ServerCAs, Certificate: c.identity.Certificate, Clock: clk,
	})
	if err != nil {
		return refuse("%s: %w", setting.EnvConfig, err)
	}
	return nil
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
	var jitter func() float64
	if n.p.rand != nil {
		jitter = rand.New(n.p.rand).Float64 //nolint:gosec // G404: jitter, not a secret.
	}
	s, err := session.New(session.Config{
		Client: c.client, Store: c.identity, Enroller: enroller, Ready: n.tracker.Ready, Rollouts: c.rollouts,
		Count: c.count.Publish, Revocations: n.feed, Version: n.version, SchemaLevels: c.levels, MaxContent: n.pipe.Limits().MaxSourceBytes,
		Status: rt, Metrics: m, Clock: clk, Rand: jitter, Logger: rt.Logger(componentControlStream),
	})
	if err != nil {
		return nil, err
	}
	if err := meter.GaugeFunc(catalog.NodeDetachedSeconds, nil, s.DetachedSeconds); err != nil {
		return nil, err
	}
	return s, nil
}

// dialEnroll returns the client of one Enrollment, which trusts the server
// CA its credential names alone and presents no certificate.
func (n *node) dialEnroll(serverCA string) (enrollment.Caller, error) {
	c, err := controlstream.NewClient(controlstream.ClientOptions{
		Address: n.s.ControlAddress, ServerCAs: func() []string { return []string{serverCA} }, Clock: n.clk,
	})
	if err != nil {
		return nil, err
	}
	return c, nil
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

// schemaLevels returns the highest schema level this build serves per
// apiVersion, which Hello and EnrollRequest report.
func schemaLevels() (map[string]uint32, error) {
	set, err := schemaidx.Embedded()
	if err != nil {
		return nil, err
	}
	out := map[string]uint32{}
	for _, v := range buildinfo.Get().APIVersions {
		x, ok := set.Index(v)
		if !ok {
			return nil, fmt.Errorf("no embedded schema for apiVersion %q", v)
		}
		out[v] = uint32(x.Level()) //nolint:gosec // G115: a schema level counts the releases that changed a schema.
	}
	return out, nil
}

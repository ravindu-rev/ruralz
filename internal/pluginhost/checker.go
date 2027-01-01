// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/configschema"
)

// Checker is the online stage's Plugin check (hub.PluginChecker) for
// ruralz bundle build and ruralz bundle validate --online: the host a
// Node runs, so the stage reproduces what activation would refuse
// (docs/architecture/05-wasm-plugin-system.md "Failure semantics and the
// RZ-PLG registry"). Each binary passes the structure check and the
// Plugin.spec checks and compiles at its limits.memoryBytes; each config
// instantiates the binary and runs rz_configure within the instantiate
// limit, a key field holding the handle of a throwaway key of its
// declared algorithm, while a config that holds an x-ruralz-secret value
// configures only on the Node, which resolves it; and the Revision's
// accounted compiled code, over the distinct digests of the Plugins with a
// config, the Plugins a Node compiles, stays within the limit per Node.
// Every failure is deterministic here: a limit the stage passes, as the
// cold compilation or the instantiate limit, the Node would pass too. A filter of
// the proxy-wasm ABI that imports functions which a Node does not serve is a warning.
// The instance of one may take 10 s to start, one config after the other: after one
// that did not end in time the check tries no other config of the Plugin, and a ctx
// that ends meanwhile is an error that says for which one the check waited.
//
// NewChecker makes one whose checks may run side by side.
type Checker struct {
	// Clock times compiles and calls; nil uses clock.Real().
	Clock clock.Clock
	// Logger receives guest logs; nil discards them.
	Logger *slog.Logger
	// Rand feeds the throwaway keys and random_get; nil uses crypto/rand.
	Rand io.Reader

	// compiler and compileIn are those of the Options of the check's Engine.
	compiler  func() bool
	compileIn compileFunc
}

// NewChecker returns a Checker with a clock, for checks that may run side by side, as
// those of several Environments do. wazero sets its own version on the first use of its
// compiler in a process, in a variable without a lock, so NewChecker uses it once before
// any check does.
func NewChecker(clk clock.Clock) Checker {
	supported := compilerSupported()
	return Checker{Clock: clk, compiler: func() bool { return supported }}
}

// Compile-time check of the contract.
var _ hub.PluginChecker = Checker{}

// binaries is the Source of a Checker: the fetched binaries by digest.
type binaries map[revision.Digest][]byte

// Fetch implements Source.
func (b binaries) Fetch(_ context.Context, image string, d revision.Digest) ([]byte, error) {
	bin, ok := b[d]
	if !ok {
		return nil, errcode.Wrap(CodeArtifact, fmt.Errorf("the artifact of %s was not fetched", image))
	}
	return bin, nil
}

// Check implements hub.PluginChecker.
func (c Checker) Check(ctx context.Context, plugins []hub.PluginCheck) ([]hub.PluginFinding, error) {
	src := binaries{}
	for _, p := range plugins {
		if d, err := imageDigest(p.Spec.Image); err == nil {
			src[d] = p.Binary
		}
	}
	// NewEngine probes wazero's compiler once with a context of its own:
	// the probe serves the Engine, not this check.
	e := NewEngine(Options{Clock: c.Clock, Logger: c.Logger, Rand: c.Rand, Source: src, compiler: c.compiler, compileIn: c.compileIn})
	// The holds end with the check, so Plugins of one digest compile it once.
	var held []*digestEntry
	defer func() {
		for _, d := range held {
			e.drop(ctx, d)
		}
	}()
	var out []hub.PluginFinding
	counted := map[revision.Digest]bool{}
	var total int64
	first := ""
	for _, p := range plugins {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		memBytes, _ := limitsOf(p.Spec)
		pages := uint32(memBytes / pageBytes) //nolint:gosec // G115: limits.memoryBytes is far below 2^48.
		d, art, err := e.digest(ctx, p.Name, p.Spec, pages)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			out = append(out, pluginFinding(p.Name, "", err))
			continue
		}
		held = append(held, d)
		if len(art.unserved) > 0 {
			out = append(out, hub.PluginFinding{
				Plugin: p.Name, Severity: diag.SeverityWarning, Code: CodeArtifact, Path: diag.Path{diag.Field("spec"), diag.Field("image")},
				Message: UnservedWarning(art.unserved),
			})
		}
		if len(p.Configs) > 0 && !counted[d.digest] {
			counted[d.digest] = true
			total += d.accounted
			if first == "" {
				first = p.Name
			}
		}
		rt, err := e.compiled(ctx, d)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			out = append(out, pluginFinding(p.Name, "", err))
			continue
		}
		layout, err := configschema.Read(p.Spec.ConfigSchema)
		if err != nil {
			// Stage H refuses such a configSchema; nothing configures.
			continue
		}
		for i, cfg := range p.Configs {
			err := c.configure(ctx, e, &p, d, rt, art, layout, cfg)
			if err == nil {
				continue
			}
			if ctx.Err() != nil {
				return nil, fmt.Errorf("check Plugin %q with the config of Policy %q: %w", p.Name, cfg.Policy, ctx.Err())
			}
			f := pluginFinding(p.Name, cfg.Policy, err)
			left := len(p.Configs) - i - 1
			slow := errors.Is(err, errStartDeadline)
			if slow && left > 0 {
				f.Hint = fmt.Sprintf("Policies of this Plugin that are not checked after this one: %d", left)
			}
			out = append(out, f)
			if slow {
				break
			}
		}
	}
	if total > compiledCodeLimit {
		out = append(out, hub.PluginFinding{
			Plugin: first, Code: CodeCompiledLimit, Path: diag.Path{diag.Field("spec"), diag.Field("image")},
			Message: fmt.Sprintf("the Revision's Plugins account for %d bytes of compiled code, above the %d-byte limit per Node",
				total, compiledCodeLimit),
			Hint: "use fewer or smaller Plugin artifacts",
		})
	}
	return out, nil
}

// configure instantiates the compiled binary for cfg and runs
// rz_configure: nil when the guest accepts it or the config holds a
// secret only the Node resolves. A filter of the proxy-wasm ABI starts in the same way.
func (c Checker) configure(ctx context.Context, e *Engine, p *hub.PluginCheck, d *digestEntry, rt *runtimeEntry, art *artifact,
	layout *configschema.Layout, cfg hub.PluginConfigCheck,
) error {
	doc := jsonval.Clone(cfg.Config)
	var keys []*hostKey
	for _, r := range configschema.Refs(layout.Fields, cfg.Config) {
		if !r.Field.Key || r.Literal {
			return nil
		}
		k, err := throwawayKey(r.Field.Algorithm, keyOpsOf(r.Field.Operations), c.rand())
		if err != nil {
			return fmt.Errorf("throwaway %s key: %w", r.Field.Algorithm, err)
		}
		keys = append(keys, k)
		doc = replaceAt(doc, r.At, jsonNumber(len(keys)))
	}
	input, err := configText(layout, doc)
	if err != nil {
		return errcode.Wrap(CodeConfigRejected, fmt.Errorf("plugin Policy %q config: %w", cfg.Policy, err))
	}
	memBytes, timeout := limitsOf(p.Spec)
	pl := &pool{
		e: e, d: d, rt: rt, pages: uint32(memBytes / pageBytes), memBytes: memBytes, timeout: timeout, phases: art.phases, n: 1, //nolint:gosec // G115: limits.memoryBytes is far below 2^48.
		config: input, keys: keys, refs: 1,
	}
	if art.abi == guestFilter {
		pl.pw = newPWPool(art.version, &pwShared{}, 1)
	}
	pl.configBinding = &binding{
		policy: cfg.Policy, plugin: p.Name, rootID: p.Spec.RootID, class: phase.ClassCustom, caps: parseCapabilities(p.Spec.Capabilities),
		events: &eventNames{}, logs: &logLimiter{clk: e.clk}, logger: e.log,
	}
	inst, err := pl.newInstance(ctx)
	if err != nil {
		return pl.warmError(cfg.Policy, err)
	}
	inst.close(ctx)
	return nil
}

// rand returns the Checker's random source.
func (c Checker) rand() io.Reader {
	if c.Rand == nil {
		return rand.Reader
	}
	return c.Rand
}

// throwawayKey generates a key of alg for ops: an HMAC secret of the
// hash's size, or an RSA 2048-bit, ECDSA or Ed25519 private key, which
// rz_configure may use through its handle and nothing keeps.
func throwawayKey(alg string, ops keyOp, r io.Reader) (*hostKey, error) {
	k := &hostKey{alg: alg, ops: ops}
	var signer crypto.Signer
	var err error
	switch alg {
	case "HS256", "HS384", "HS512":
		h, _ := jwaHash(alg)
		k.secret = make([]byte, h.Size())
		_, err = io.ReadFull(r, k.secret)
		return k, err
	case "RS256", "RS384", "RS512", "PS256", "PS384", "PS512":
		signer, err = rsa.GenerateKey(r, 2048)
	case "ES256":
		signer, err = ecdsa.GenerateKey(elliptic.P256(), r)
	case "ES384":
		signer, err = ecdsa.GenerateKey(elliptic.P384(), r)
	case "ES512":
		signer, err = ecdsa.GenerateKey(elliptic.P521(), r)
	case "EdDSA":
		_, signer, err = ed25519.GenerateKey(r)
	default:
		return nil, fmt.Errorf("pluginhost: unknown JWA algorithm %q", alg)
	}
	if err != nil {
		return nil, err
	}
	k.signer, k.public = signer, signer.Public()
	return k, nil
}

// pluginFinding is the finding of a Plugin, or of one of its plugin
// Policies, failing with err: its RZ code, RZ-CFG-028 when it carries
// none.
func pluginFinding(plugin, policy string, err error) hub.PluginFinding {
	code, ok := errcode.CodeOf(err)
	if !ok {
		code = CodeArtifact
	}
	var f *failure
	msg := err.Error()
	if errors.As(err, &f) {
		msg = f.err.Error()
	}
	out := hub.PluginFinding{Plugin: plugin, Policy: policy, Code: code, Message: msg}
	switch {
	case policy != "":
		out.Path = diag.Path{diag.Field("spec"), diag.Field("config")}
	case code == CodeArtifact || code == CodeStructure || code == CodeCompile:
		out.Path = diag.Path{diag.Field("spec"), diag.Field("image")}
	case code == CodeCapability:
		out.Path = diag.Path{diag.Field("spec"), diag.Field("capabilities")}
	default:
		out.Path = diag.Path{diag.Field("spec")}
	}
	return out
}

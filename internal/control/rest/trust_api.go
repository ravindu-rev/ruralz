// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Trust is what the trust resource serves and changes.
type Trust struct {
	// Keys is the key custody; nil serves no trust.
	Keys *keys.Custodian
	// PluginTrustPolicy returns process configuration's
	// pluginTrustPolicy, empty for none, which reaches Nodes only in the
	// next anchor set; nil is none.
	PluginTrustPolicy func() json.RawMessage
}

// trustResource is the deployment's trust: the trust root's chain, the
// anchor sets it signs offline and the online keys they list. Reading it
// is a leader operation, since the next anchor set carries the leader's
// process configuration.
func trustResource() resource {
	return resource{
		operations: []Operation{
			{Name: "trust.get", Method: http.MethodGet, Path: "/api/v1/trust", Role: access.RoleViewer, Bootstrap: true, Placing: Leader},
			{Name: "trust.rotate", Method: http.MethodPost, Path: "/api/v1/trust/rotate", Role: access.RoleAdmin, Placing: Leader},
			{Name: "trust.anchor-sets.create", Method: http.MethodPost, Path: "/api/v1/trust/anchor-sets", Role: access.RoleSecurityAdmin, StepUp: true, Placing: Leader, MaxBody: MaxBody},
			{Name: "trust.root-links.create", Method: http.MethodPost, Path: "/api/v1/trust/root-links", Role: access.RoleSecurityAdmin, StepUp: true, Placing: Leader, MaxBody: MaxBody},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{
				"trust.get": s.getTrust, "trust.rotate": s.rotateKey, "trust.anchor-sets.create": s.uploadAnchorSet,
				"trust.root-links.create": s.uploadRootLink,
			}
		},
	}
}

// trustView is the deployment's trust. Its two fingerprints are what a
// Node's first dial pins, as enrollment tokens and a pod's projected
// ConfigMap name them.
type trustView struct {
	TrustRootFingerprint string `json:"trustRootFingerprint,omitempty"`
	ServerCAFingerprint  string `json:"serverCaFingerprint,omitempty"`
	// Roots is the trust root's chain, the pinned root first, and
	// RootLinks the Signed links that extended it, in order.
	Roots     []signed.Root     `json:"roots"`
	RootLinks []signed.Envelope `json:"rootLinks"`
	// StoreEpoch, AnchorSet and SignedAnchorSet are the current storeEpoch
	// and the accepted anchor set with the Signed form Nodes verify.
	StoreEpoch      *signed.Time      `json:"storeEpoch,omitempty"`
	AnchorSet       *signed.AnchorSet `json:"anchorSet,omitempty"`
	SignedAnchorSet *signed.Envelope  `json:"signedAnchorSet,omitempty"`
	OnlineKeys      []onlineKeyView   `json:"onlineKeys"`
	ActiveKeyID     string            `json:"activeKeyId,omitempty"`
	PendingKeyID    string            `json:"pendingKeyId,omitempty"`
	// NextAnchorSet is the file ruralz trust sign takes.
	NextAnchorSet *signed.UnsignedAnchorSet `json:"nextAnchorSet,omitempty"`
}

// onlineKeyView is one held online key, never its private half.
type onlineKeyView struct {
	KeyID     string        `json:"keyId"`
	PublicKey []byte        `json:"publicKey"`
	Created   time.Time     `json:"created"`
	External  bool          `json:"external"`
	State     keys.KeyState `json:"state"`
}

// onlineKeyOf returns a held key's view.
func onlineKeyOf(k keys.HeldKey) onlineKeyView {
	return onlineKeyView{KeyID: k.KeyID, PublicKey: k.PublicKey, Created: k.Created, External: k.External, State: k.State}
}

// custodian returns the key custody; a server without one serves no
// trust.
func (s *Server) custodian() (*keys.Custodian, error) {
	if s.o.Trust.Keys == nil {
		return nil, errcode.Errorf(keys.CodeKeyUnavailable, "this server keeps no keys")
	}
	return s.o.Trust.Keys, nil
}

// getTrust answers the deployment's trust. The bootstrap credential reads
// the two fingerprints Nodes pin and nothing else
// (docs/architecture/04-control-plane-and-gitops.md "Bootstrap credential").
func (s *Server) getTrust(w http.ResponseWriter, req *request) error {
	t, err := s.trust()
	if err != nil {
		return err
	}
	if req.principal.Kind == access.KindBootstrap {
		t = trustView{
			TrustRootFingerprint: t.TrustRootFingerprint, ServerCAFingerprint: t.ServerCAFingerprint,
			Roots: []signed.Root{}, RootLinks: []signed.Envelope{}, OnlineKeys: []onlineKeyView{},
		}
	}
	return writeJSON(w, http.StatusOK, t)
}

// trust returns the deployment's trust as it is now.
func (s *Server) trust() (trustView, error) {
	c, err := s.custodian()
	if err != nil {
		return trustView{}, err
	}
	t, err := c.Trust()
	if err != nil {
		return trustView{}, err
	}
	out := trustView{
		ServerCAFingerprint: t.ServerCAFingerprint, Roots: t.Chain.Roots, RootLinks: t.Links,
		StoreEpoch: t.StoreEpoch, AnchorSet: t.AnchorSet, SignedAnchorSet: t.SignedAnchorSet,
		OnlineKeys: make([]onlineKeyView, 0, len(t.Keys)), ActiveKeyID: t.KeyID(keys.KeyActive), PendingKeyID: t.KeyID(keys.KeyPending),
	}
	if n := len(out.Roots); n > 0 {
		out.TrustRootFingerprint = out.Roots[n-1].KeyID
	} else {
		out.Roots = []signed.Root{}
	}
	if out.RootLinks == nil {
		out.RootLinks = []signed.Envelope{}
	}
	for _, k := range t.Keys {
		out.OnlineKeys = append(out.OnlineKeys, onlineKeyOf(k))
	}
	var policy json.RawMessage
	if s.o.Trust.PluginTrustPolicy != nil {
		policy = s.o.Trust.PluginTrustPolicy()
	}
	if next, ok := t.NextAnchorSet(policy); ok {
		out.NextAnchorSet = &next
	}
	return out, nil
}

// rotateKey creates the next online key and answers its public half, for
// the next anchor set to add. With an external signer the operator
// creates the key there: the one it names answers 200 when an earlier
// rotation recorded it and no anchor set lists it yet, and is refused once
// the deployment uses or used it.
func (s *Server) rotateKey(w http.ResponseWriter, req *request) error {
	c, err := s.custodian()
	if err != nil {
		return err
	}
	k, created, err := c.CreateOnlineKey(req.r.Context(), func(k signed.OnlineKey) ([]byte, error) {
		return s.entry(req, audit.ActionTrustPolicyChanged, "online key "+k.KeyID, audit.ResultSuccess)
	})
	switch {
	case errors.Is(err, keys.ErrUnlistedKeys):
		return fmt.Errorf("%w: %w", access.ErrExists, err)
	case err != nil:
		return err
	case created:
		return writeJSON(w, http.StatusCreated, onlineKeyOf(k))
	case k.State == keys.KeyNew:
		return writeJSON(w, http.StatusOK, onlineKeyOf(k))
	}
	return fmt.Errorf("%w: the external signer names online key %s, which is %s here: create the next key in the signer, restart Ruralz Control, then rotate",
		access.ErrExists, k.KeyID, k.State)
}

// uploadAnchorSet accepts a root-signed anchor set and answers the
// deployment's trust with it.
func (s *Server) uploadAnchorSet(w http.ResponseWriter, req *request) error {
	c, err := s.custodian()
	if err != nil {
		return err
	}
	return s.upload(w, req, func(env signed.Envelope) string {
		var set signed.AnchorSet
		if json.Unmarshal(env.Payload, &set) != nil {
			return "anchor set"
		}
		return "anchor set version " + set.Version.UTC().Format(time.RFC3339Nano)
	}, func(ctx context.Context, env signed.Envelope, entry []byte) error {
		_, err := c.AcceptAnchorSet(ctx, env, entry)
		return err
	})
}

// uploadRootLink accepts a root link the newest root signed and answers
// the deployment's trust with it.
func (s *Server) uploadRootLink(w http.ResponseWriter, req *request) error {
	c, err := s.custodian()
	if err != nil {
		return err
	}
	return s.upload(w, req, func(env signed.Envelope) string {
		var link signed.RootLink
		if json.Unmarshal(env.Payload, &link) != nil {
			return "root link"
		}
		sum := sha256.Sum256(link.RootKey)
		return "root link to root sha256:" + hex.EncodeToString(sum[:])
	}, c.AcceptRootLink)
}

// upload reads the Signed object ruralz trust sign wrote, accepts it with
// its audit entry and answers the trust after it. target names the object
// for that entry from content not verified yet, which commits only with
// the object accept verified. An object whose signature does not verify
// commits a signature.failed entry instead.
func (s *Server) upload(w http.ResponseWriter, req *request, target func(signed.Envelope) string, accept func(context.Context, signed.Envelope, []byte) error) error {
	b, err := io.ReadAll(req.r.Body)
	if err != nil {
		return err
	}
	env, err := signed.ParseEnvelope(b)
	if err != nil {
		return errcode.Errorf(access.CodeInvalid, "the request body is not a Signed object, as ruralz trust sign writes: %v", err)
	}
	sum := sha256.Sum256(env.Payload)
	what, digest := target(env), "sha256:"+hex.EncodeToString(sum[:])
	entry, err := s.digestEntry(req, audit.ActionTrustPolicyChanged, what, audit.ResultSuccess, digest)
	if err != nil {
		return err
	}
	if err := accept(req.r.Context(), env, entry); err != nil {
		if errors.Is(err, signed.ErrSignature) {
			s.auditBadSignature(req, what, digest)
		}
		return err
	}
	t, err := s.trust()
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, t)
}

// digestEntry builds an audit entry of the request naming a digest.
func (s *Server) digestEntry(req *request, action, target, result, digest string) ([]byte, error) {
	return audit.Entry{
		Time: s.o.Clock.Now(), Actor: req.principal.Actor(), Role: req.op.Role, Action: action, Target: target,
		Digests: []string{digest}, Source: req.source, Result: result,
	}.Encode()
}

// auditBadSignature commits the audit entry of an uploaded object whose
// signature does not verify. The refusal answers either way, so a failure
// to commit is logged.
func (s *Server) auditBadSignature(req *request, target, digest string) {
	entry, err := s.digestEntry(req, audit.ActionSignatureFailed, target, audit.ResultFailure, digest)
	if err == nil {
		_, err = s.o.Store.Propose(req.r.Context(), controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{entry}}}})
	}
	if err != nil {
		s.o.Logger.WarnContext(req.r.Context(), "the audit entry of a refused signature did not commit", slog.String(catalog.KeyError, err.Error()))
	}
}

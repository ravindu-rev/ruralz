// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package trust is the trust noun of the ruralz CLI: the offline work of
// Ruralz Control's trust root (docs/reference/01-cli-and-api-surface.md
// "Trust root verbs"). ruralz trust sign signs an anchor set, a root link
// or a retirement record with the root's key on the host that holds it,
// never through Ruralz Control, writing the Signed form Ruralz Control
// accepts
// (docs/architecture/04-control-plane-and-gitops.md "Revision signing and
// verification").
package trust

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// Options are the dependencies of the trust commands.
type Options struct {
	// Clock stamps the version of an object that carries none; nil is
	// clock.Real().
	Clock clock.Clock
}

// envCosignPassword holds an encrypted root key's password.
const envCosignPassword = "COSIGN_PASSWORD"

// maxInput bounds the unsigned object a FILE holds.
const maxInput = signed.MaxPayload

const signHelp = `Signs FILE, an unsigned anchor set, root link or retirement record in
JSON, with the trust root's key from --root-key-file, and writes its
Signed form, the payload in RFC 8785 canonical JSON with the key's ID
and an ECDSA P-256 signature, to --output-file for Ruralz Control.

An anchor set holds onlineKeys, serverCaFingerprint, storeEpoch, and
optionally pluginTrustPolicy and compromisedSince. A root link holds
rootKey, the next root's DER public key in base64, and optionally
previousKeyId, which must name the signing key. A retirement record,
which ruralz control restore --prepare prints, holds retiredStoreEpoch
and serverCaFingerprint, naming the deployment a restore retires. A
missing version takes the signing time, and an anchor set without
storeEpoch opens a new storeEpoch at its version, as restores and
emergency removals need.

--root-key-file reads cosign's encrypted key, its password in
COSIGN_PASSWORD, or an unencrypted PKCS #8 ECDSA P-256 key.`

// Specs returns the trust noun's rows.
func Specs(o Options) []command.Spec {
	return []command.Spec{
		{Path: []string{"trust"}, Summary: "Sign trust root objects offline"},
		{
			Path: []string{"trust", "sign"}, Summary: "Sign an anchor set, root link or retirement record offline", Help: signHelp,
			Args: []command.Arg{{Name: "FILE", Usage: "The unsigned anchor set, root link or retirement record, in JSON", Complete: command.CompleteFile}},
			New:  func() command.Command { return &signCommand{opts: o} },
		},
	}
}

// signCommand is ruralz trust sign.
type signCommand struct {
	opts    Options
	keyFile string
	output  string
}

// Flags binds the flags.
func (c *signCommand) Flags(f *command.Flags) {
	f.String(&c.keyFile, "root-key-file", "PATH", "", "The trust root's key (required)", command.CompleteFile)
	f.String(&c.output, "output-file", "PATH", "", "Where the Signed object goes (required)", command.CompleteFile)
}

// Run signs FILE.
func (c *signCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	if len(args) != 1 {
		return command.Usagef("ruralz trust sign takes FILE")
	}
	if c.keyFile == "" || c.output == "" {
		return command.Usagef("--root-key-file and --output-file are required")
	}
	data, err := readInput(args[0])
	if err != nil {
		return command.NoResultf("%s: %w", args[0], err)
	}
	password, set := sio.LookupEnv(envCosignPassword)
	key, err := signing.LoadPrivateKey(c.keyFile, []byte(password), set)
	if err != nil {
		return command.NoResultf("--root-key-file: %w", err)
	}
	clk := c.opts.Clock
	if clk == nil {
		clk = clock.Real()
	}
	content, summary, err := prepare(data, &key.PublicKey, signed.Time{Time: clk.Now().UTC()})
	if err != nil {
		return command.NoResultf("%s: %w", args[0], err)
	}
	env, err := signed.Sign(ctx, signed.KeySigner{Key: key}, content)
	if err != nil {
		return command.NoResultf("sign: %w", err)
	}
	out, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return command.NoResultf("encode the Signed object: %w", err)
	}
	if err := command.WriteFileAtomic(c.output, append(out, '\n'), 0o600); err != nil {
		return command.NoResultf("--output-file: %w", err)
	}
	_, _ = fmt.Fprintf(sio.Stdout, "%s, signed by root %s, written to %s\n", summary, env.KeyID, c.output)
	return nil
}

// readInput reads FILE within maxInput bytes.
func readInput(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the file the user names.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxInput+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxInput {
		return nil, fmt.Errorf("over %d bytes", maxInput)
	}
	return b, nil
}

// unsignedAnchorSet is an anchor set before signing: version and
// storeEpoch may be missing.
type unsignedAnchorSet struct {
	Version             *signed.Time       `json:"version"`
	StoreEpoch          *signed.Time       `json:"storeEpoch"`
	OnlineKeys          []signed.OnlineKey `json:"onlineKeys"`
	ServerCAFingerprint string             `json:"serverCaFingerprint"`
	PluginTrustPolicy   json.RawMessage    `json:"pluginTrustPolicy,omitempty"`
	CompromisedSince    *signed.Time       `json:"compromisedSince,omitempty"`
}

// unsignedRootLink is a root link before signing.
type unsignedRootLink struct {
	Version       *signed.Time `json:"version"`
	PreviousKeyID string       `json:"previousKeyId"`
	RootKey       []byte       `json:"rootKey"`
}

// unsignedRetirementRecord is a retirement record before signing.
type unsignedRetirementRecord struct {
	Version             *signed.Time `json:"version"`
	RetiredStoreEpoch   *signed.Time `json:"retiredStoreEpoch"`
	ServerCAFingerprint string       `json:"serverCaFingerprint"`
}

// prepare decodes an unsigned anchor set, root link or retirement record
// strictly, fills what signing supplies, validates it and returns the
// content with a line describing it.
func prepare(data []byte, root *ecdsa.PublicKey, now signed.Time) (any, string, error) {
	if err := jsonval.Validate(data, jsonval.ScanOptions{}); err != nil {
		return nil, "", err
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, "", fmt.Errorf("not a JSON object: %w", err)
	}
	_, isSet := probe["onlineKeys"]
	_, isLink := probe["rootKey"]
	_, isRetire := probe["retiredStoreEpoch"]
	switch {
	case isSet && !isLink && !isRetire:
		return prepareAnchorSet(data, now)
	case isLink && !isSet && !isRetire:
		return prepareRootLink(data, root, now)
	case isRetire && !isSet && !isLink:
		return prepareRetirementRecord(data, now)
	default:
		return nil, "", fmt.Errorf("not one of an anchor set, which holds onlineKeys, a root link, which holds rootKey, or a retirement record, which holds retiredStoreEpoch")
	}
}

// prepareRetirementRecord fills version.
func prepareRetirementRecord(data []byte, now signed.Time) (any, string, error) {
	var u unsignedRetirementRecord
	if err := strict(data, &u); err != nil {
		return nil, "", fmt.Errorf("retirement record: %w", err)
	}
	if u.RetiredStoreEpoch == nil {
		return nil, "", fmt.Errorf("retirement record: retiredStoreEpoch is required")
	}
	r := signed.RetirementRecord{Version: now, RetiredStoreEpoch: *u.RetiredStoreEpoch, ServerCAFingerprint: u.ServerCAFingerprint}
	if u.Version != nil {
		r.Version = *u.Version
	}
	if err := r.Validate(); err != nil {
		return nil, "", fmt.Errorf("retirement record: %w", err)
	}
	return r, fmt.Sprintf("retirement record version %s retiring storeEpoch %s of server CA %s", r.Version.UTC().Format(time.RFC3339Nano),
		r.RetiredStoreEpoch.UTC().Format(time.RFC3339Nano), r.ServerCAFingerprint), nil
}

// strict decodes data into v, refusing unknown members.
func strict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// prepareAnchorSet fills version and, for a set opening an epoch,
// storeEpoch.
func prepareAnchorSet(data []byte, now signed.Time) (any, string, error) {
	var u unsignedAnchorSet
	if err := strict(data, &u); err != nil {
		return nil, "", fmt.Errorf("anchor set: %w", err)
	}
	set := signed.AnchorSet{
		Version: now, OnlineKeys: u.OnlineKeys, ServerCAFingerprint: u.ServerCAFingerprint,
		PluginTrustPolicy: u.PluginTrustPolicy, CompromisedSince: u.CompromisedSince,
	}
	if u.Version != nil {
		set.Version = *u.Version
	}
	set.StoreEpoch = set.Version
	if u.StoreEpoch != nil {
		set.StoreEpoch = *u.StoreEpoch
	}
	if err := set.Validate(); err != nil {
		return nil, "", fmt.Errorf("anchor set: %w", err)
	}
	what := "carrying storeEpoch " + set.StoreEpoch.UTC().Format(time.RFC3339Nano)
	if set.OpensEpoch() {
		what = "opening a new storeEpoch"
	}
	return set, fmt.Sprintf("anchor set version %s with %d online keys, %s", set.Version.UTC().Format(time.RFC3339Nano), len(set.OnlineKeys), what), nil
}

// prepareRootLink fills version and previousKeyId, which must name the
// signing root, and checks the next root is another P-256 key.
func prepareRootLink(data []byte, root *ecdsa.PublicKey, now signed.Time) (any, string, error) {
	var u unsignedRootLink
	if err := strict(data, &u); err != nil {
		return nil, "", fmt.Errorf("root link: %w", err)
	}
	rootID, err := signed.KeyID(root)
	if err != nil {
		return nil, "", fmt.Errorf("--root-key-file: %w", err)
	}
	link := signed.RootLink{Version: now, PreviousKeyID: rootID, RootKey: u.RootKey}
	if u.Version != nil {
		link.Version = *u.Version
	}
	if u.PreviousKeyID != "" && u.PreviousKeyID != rootID {
		return nil, "", fmt.Errorf("root link: previousKeyId %s is not the signing key %s", u.PreviousKeyID, rootID)
	}
	next, err := signed.ParsePublicKey(u.RootKey)
	if err != nil {
		return nil, "", fmt.Errorf("root link: rootKey: %w", err)
	}
	nextID, err := signed.KeyID(next)
	if err != nil {
		return nil, "", err
	}
	if nextID == rootID {
		return nil, "", fmt.Errorf("root link: rootKey is the signing key itself")
	}
	if _, err := link.Version.Nanos(); err != nil {
		return nil, "", fmt.Errorf("root link: version: %w", err)
	}
	return link, fmt.Sprintf("root link version %s to root %s", link.Version.UTC().Format(time.RFC3339Nano), nextID), nil
}

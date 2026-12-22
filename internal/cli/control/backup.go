// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// EnvConfig names the replica's process configuration file, whose
// key-encryption keys restore reads.
const EnvConfig = "RURALZ_CONFIG"

// backupHelp is ruralz control backup's help.
const backupHelp = `Takes a backup through POST /api/v1/backup: the Control Store at one
index with every content object it references, which the leader
encrypts with HPKE to every public key backup.recipientFiles[] names in
its process configuration and signs with its online key. The command
verifies the signature before it writes --output-file, as the private
keys that decrypt backups stay offline. With --revocation-list-file it
also writes the Node revocation list, revoked node.ids and certificate
serials, which the online key signs too. An admin API token suffices;
downloads are audited.`

// backupCommand is ruralz control backup.
type backupCommand struct {
	opts                       Options
	control, tokenFile, caFile string
	output, revocations        string
}

// Flags binds the flags.
func (c *backupCommand) Flags(f *command.Flags) {
	f.String(&c.control, "control", "URL", "", "The REST API base, such as https://control.example:8090 (required)", command.CompleteNone)
	f.String(&c.tokenFile, "token-file", "PATH", "", "The API token (required)", command.CompleteFile)
	f.String(&c.caFile, "ca-file", "PATH", "", "Extra trust anchors for the REST API", command.CompleteFile)
	f.OutputFile(&c.output, "Where the backup goes (required)")
	f.String(&c.revocations, "revocation-list-file", "PATH", "", "Where the signed Node revocation list goes", command.CompleteFile)
}

// Run takes the backup.
func (c *backupCommand) Run(ctx context.Context, sio command.IO, _ []string) error {
	if c.output == "" {
		return command.Usagef("--output-file is required")
	}
	client, err := restclient.New(restclient.Config{URL: c.control, TokenFile: c.tokenFile, CAFile: c.caFile}, restclient.Options{Prompt: c.opts.Prompt, Stderr: sio.Stderr, Clock: c.opts.Clock})
	if err != nil {
		return err
	}
	checked, size, err := download(ctx, client, c.output)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(sio.Stdout, "backup %s at index %d, %d bytes, encrypted to %d keys and signed by %s, written to %s\n",
		checked.Header.ID, checked.Header.Index, size, len(checked.Header.Recipients), checked.Signer, c.output)
	if c.revocations == "" {
		return nil
	}
	var env signed.Envelope
	if err := client.Call(ctx, http.MethodGet, "/api/v1/backup/revocation-list", nil, &env); err != nil {
		return err
	}
	list, err := backup.CheckRevocationList(checked, env)
	if err != nil {
		return command.NoResultf("the Node revocation list: %w", err)
	}
	b, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	if err := command.WriteFileAtomic(c.revocations, append(b, '\n'), 0o600); err != nil {
		return command.NoResultf("--revocation-list-file: %w", err)
	}
	_, _ = fmt.Fprintf(sio.Stdout, "Node revocation list at index %d, %d node.ids and %d serials, written to %s\n",
		list.Index, len(list.NodeIDs), len(list.Serials), c.revocations)
	return nil
}

// download streams a backup into a temporary file beside path, checks
// its header and signature, and renames it into place.
func download(ctx context.Context, client *restclient.Client, path string) (backup.Checked, int64, error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return backup.Checked{}, 0, command.NoResultf("--output-file: %w", err)
	}
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return backup.Checked{}, 0, command.NoResultf("--output-file: %w", err)
	}
	if _, err := client.Download(ctx, http.MethodPost, "/api/v1/backup", tmp); err != nil {
		return backup.Checked{}, 0, err
	}
	if err := tmp.Sync(); err != nil {
		return backup.Checked{}, 0, command.NoResultf("--output-file: %w", err)
	}
	size, err := tmp.Seek(0, io.SeekCurrent)
	if err != nil {
		return backup.Checked{}, 0, command.NoResultf("--output-file: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return backup.Checked{}, 0, command.NoResultf("--output-file: %w", err)
	}
	checked, err := backup.Check(tmp)
	if err != nil {
		return backup.Checked{}, 0, command.NoResultf("the backup does not verify: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return backup.Checked{}, 0, command.NoResultf("--output-file: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return backup.Checked{}, 0, command.NoResultf("--output-file: %w", err)
	}
	done = true
	return checked, size, nil
}

// restoreHelp is ruralz control restore's help.
const restoreHelp = `Restores a backup on the host of an empty Control Store, never through
REST, in two runs, reading the key-encryption keys from the replica's
RURALZ_CONFIG file.

With --prepare it verifies FILE with --backup-key-file, the private key
matching one of the backup's recipients, generates the restored
deployment's online key in --data-dir, wrapped under the key-encryption
key, and prints in JSON the key, an unsigned anchor set holding it and an
unsigned retirement record naming the backed-up deployment, for the
offline root to sign with ruralz trust sign.

Without it, it verifies FILE again, requires --anchor-set, root-signed,
opening a storeEpoch above the backup's and listing the prepared key,
and restores into --data-dir with this replica the one voter at
--advertise under a new server ID; others then join. With
--revocation-list, earlier Node certificates stay valid unless listed;
without it, every Node re-enrolls. --retirement-record stores the signed
retirement record. The restored deployment starts in the restore hold.

A refusal is RZ-CP-015 and leaves the prepared key alone in --data-dir,
so a corrected command runs again. Until the restore completes, ruralz
control serve and join refuse that directory.`

// restoreCommand is ruralz control restore.
type restoreCommand struct {
	opts                    Options
	prepare                 bool
	dataDir, keyFile        string
	advertise, anchorSet    string
	revocations, retirement string
}

// Flags binds the flags.
func (c *restoreCommand) Flags(f *command.Flags) {
	f.Bool(&c.prepare, "prepare", "Prepare the restore: generate the new online key and print what the root signs")
	f.String(&c.dataDir, "data-dir", "PATH", "", "The empty data directory; default RURALZ_DATA_DIR", command.CompleteDir)
	f.String(&c.keyFile, "backup-key-file", "PATH", "", "The backup private key (required)", command.CompleteFile)
	f.String(&c.advertise, "advertise", "HOST:8092", "", "The restored replica's peer address", command.CompleteNone)
	f.String(&c.anchorSet, "anchor-set", "PATH", "", "The root-signed anchor set holding the prepared key", command.CompleteFile)
	f.String(&c.revocations, "revocation-list", "PATH", "", "The signed Node revocation list", command.CompleteFile)
	f.String(&c.retirement, "retirement-record", "PATH", "", "The signed retirement record", command.CompleteFile)
}

// Run prepares or restores.
func (c *restoreCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	if len(args) != 1 {
		return command.Usagef("ruralz control restore takes FILE, the backup")
	}
	if c.keyFile == "" {
		return command.Usagef("--backup-key-file is required")
	}
	if c.prepare && (c.advertise != "" || c.anchorSet != "" || c.revocations != "" || c.retirement != "") {
		return command.Usagef("--prepare takes only FILE, --data-dir and --backup-key-file")
	}
	if !c.prepare && (c.advertise == "" || c.anchorSet == "") {
		return command.Usagef("--advertise and --anchor-set are required to restore; run --prepare first")
	}
	dir, err := dataDir(sio, c.dataDir)
	if err != nil {
		return err
	}
	key, err := backup.LoadKey(c.keyFile)
	if err != nil {
		return command.NoResultf("--backup-key-file: %w", err)
	}
	kek, previous, err := keyEncryptionKeys(ctx, sio)
	if err != nil {
		return err
	}
	clk := c.opts.Clock
	if c.prepare {
		p, err := backup.Prepare(ctx, backup.PrepareOptions{Backup: args[0], DataDir: dir, Key: key, KEK: kek, Clock: clk})
		if err != nil {
			return command.NoResult(err)
		}
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(sio.Stdout, "%s\n", b)
		_, _ = fmt.Fprintf(sio.Stderr, "prepared online key %s in %s for backup %s at index %d; sign anchorSet and retirementRecord with ruralz trust sign, then restore\n",
			p.OnlineKey.KeyID, dir, p.Backup.Header.ID, p.Backup.Header.Index)
		return nil
	}
	opts := backup.RestoreOptions{
		Backup: args[0], DataDir: dir, Key: key, KEK: kek, PreviousKEK: previous, Advertise: c.advertise,
		BinaryVersion: buildinfo.Get().Version, Clock: clk,
	}
	if opts.AnchorSet, err = backup.ReadSigned(c.anchorSet); err != nil {
		return command.NoResultf("--anchor-set: %w", err)
	}
	for _, f := range []struct {
		flag, path string
		dst        **signed.Envelope
	}{{"--revocation-list", c.revocations, &opts.RevocationList}, {"--retirement-record", c.retirement, &opts.RetirementRecord}} {
		if f.path == "" {
			continue
		}
		env, err := backup.ReadSigned(f.path)
		if err != nil {
			return command.NoResultf("%s: %w", f.flag, err)
		}
		*f.dst = &env
	}
	res, err := backup.Restore(ctx, opts)
	if err != nil {
		return command.NoResult(err)
	}
	revocations := "without a Node revocation list: every Node re-enrolls"
	if res.Revocations {
		revocations = "with the Node revocation list"
	}
	_, _ = fmt.Fprintf(sio.Stdout, "restored backup %s at index %d into %s as server %s at %s, storeEpoch %s, %s, in the restore hold; start it with ruralz control serve\n",
		res.Backup.Header.ID, res.Backup.Header.Index, dir, res.ServerID, res.Advertise, res.StoreEpoch.UTC().Format(time.RFC3339Nano), revocations)
	return nil
}

// keyEncryptionKeys reads the key-encryption keys the replica's process
// configuration names.
func keyEncryptionKeys(ctx context.Context, sio command.IO) (*keys.KEK, *keys.KEK, error) {
	path, ok := sio.LookupEnv(EnvConfig)
	if !ok || path == "" {
		return nil, nil, command.Usagef("%s must name the replica's process configuration, whose keyEncryptionKeyFile restore reads", EnvConfig)
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: the process configuration file the operator names.
	if err != nil {
		return nil, nil, command.NoResultf("%s: %w", EnvConfig, err)
	}
	cfg, err := config.Parse(ctx, data, path)
	if err != nil {
		return nil, nil, command.NoResultf("%s: %w", EnvConfig, err)
	}
	kek, err := keys.LoadKEK(cfg.KeyEncryptionKeyFile)
	if err != nil {
		return nil, nil, command.NoResultf("keyEncryptionKeyFile: %w", err)
	}
	if cfg.PreviousKeyEncryptionKeyFile == "" {
		return kek, nil, nil
	}
	previous, err := keys.LoadKEK(cfg.PreviousKeyEncryptionKeyFile)
	if err != nil {
		return nil, nil, command.NoResultf("previousKeyEncryptionKeyFile: %w", err)
	}
	return kek, previous, nil
}

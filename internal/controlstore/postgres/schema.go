// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// migration is one version of the schema: the statements that make it from
// the one before, and the Control Store version that needs it. Until the
// finalize of an upgrade the replicas use the schema of the Control Store
// version before, so a binary knows the statements of both.
//
// The statements run in the transaction that advances the Control Store
// version, with the lease locked, so they have to be quick: they change
// tables, and leave it to later to fill them.
type migration struct {
	version int
	needs   controlstore.Version
	up      []string
}

// migrations returns the versions of the schema, the oldest first. Whatever
// else a version changes, ruralz.schema_version stays as it is: a replica of
// an older binary reads there that the schema is above it.
func migrations() []migration {
	return []migration{{version: 1, up: []string{
		`CREATE TABLE ruralz.schema_version (
			one boolean PRIMARY KEY DEFAULT true CHECK (one),
			version integer NOT NULL
		)`,
		// The deployment, its lease, and where its log ends. renewals counts
		// the changes of the lease, which tells one renewal from the next
		// whatever the clock does. The row changes at each renewal and each
		// append, so its page has room for the next versions of it.
		`CREATE TABLE ruralz.deployment (
			one boolean PRIMARY KEY DEFAULT true CHECK (one),
			store_id text NOT NULL,
			created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
			term bigint NOT NULL,
			holder text NOT NULL DEFAULT '',
			address text NOT NULL DEFAULT '',
			process text NOT NULL DEFAULT '',
			key_id text NOT NULL DEFAULT '',
			renewals bigint NOT NULL DEFAULT 0,
			renewed_at timestamptz,
			expires_at timestamptz,
			successor text NOT NULL DEFAULT '',
			successor_until timestamptz,
			head_index bigint NOT NULL,
			head_digest bytea NOT NULL
		) WITH (fillfactor = 50)`,
		// The terms, and the entry after which each of them wrote.
		`CREATE TABLE ruralz.term (
			term bigint PRIMARY KEY,
			id text NOT NULL,
			holder text NOT NULL,
			start_index bigint NOT NULL,
			started_at timestamptz NOT NULL DEFAULT clock_timestamp()
		)`,
		`CREATE TABLE ruralz.entry (
			index bigint PRIMARY KEY,
			term bigint NOT NULL,
			term_id text NOT NULL,
			kind smallint NOT NULL,
			digest bytea NOT NULL,
			data bytea NOT NULL
		)`,
		`CREATE TABLE ruralz.snapshot (
			index bigint PRIMARY KEY,
			digest bytea NOT NULL,
			term bigint NOT NULL,
			term_id text NOT NULL,
			size bigint NOT NULL,
			chunks integer NOT NULL,
			taken_at timestamptz NOT NULL DEFAULT clock_timestamp()
		)`,
		`CREATE TABLE ruralz.snapshot_chunk (
			index bigint NOT NULL REFERENCES ruralz.snapshot (index) ON DELETE CASCADE,
			number integer NOT NULL,
			data bytea NOT NULL,
			PRIMARY KEY (index, number)
		)`,
		`CREATE TABLE ruralz.content (
			digest bytea PRIMARY KEY,
			kind text NOT NULL,
			format text NOT NULL,
			size bigint NOT NULL,
			chunks integer NOT NULL,
			stored_at timestamptz NOT NULL DEFAULT clock_timestamp(),
			unreferenced_since timestamptz
		)`,
		`CREATE TABLE ruralz.content_chunk (
			digest bytea NOT NULL REFERENCES ruralz.content (digest) ON DELETE CASCADE,
			number integer NOT NULL,
			data bytea NOT NULL,
			PRIMARY KEY (digest, number)
		)`,
		// What is in flight between the replicas is worth nothing after a
		// crash. Unlogged, it never reaches the write-ahead log, a standby or
		// a backup, and its transactions wait for neither. The sealed bodies
		// do not compress.
		`CREATE UNLOGGED TABLE ruralz.mail (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			recipient text NOT NULL,
			sender text NOT NULL,
			server_id text NOT NULL,
			key_id text NOT NULL,
			number bigint NOT NULL,
			type text NOT NULL,
			request text NOT NULL,
			seq bigint NOT NULL,
			sent_at timestamptz NOT NULL DEFAULT clock_timestamp(),
			body bytea NOT NULL
		) WITH (autovacuum_vacuum_scale_factor = 0, autovacuum_vacuum_threshold = 1000)`,
		`ALTER TABLE ruralz.mail ALTER COLUMN body SET STORAGE EXTERNAL`,
		`CREATE INDEX mail_recipient ON ruralz.mail (recipient, id)`,
	}}}
}

// schemaFor returns the newest schema version that the Control Store version v
// needs.
func schemaFor(ms []migration, v controlstore.Version) int {
	newest := 0
	for _, m := range ms {
		if m.needs.Compare(v) <= 0 {
			newest = m.version
		}
	}
	return newest
}

// newestSchema returns the newest schema version that this binary knows.
func (d *database) newestSchema() int { return d.migrations[len(d.migrations)-1].version }

// checkSchema returns the halt of a replica that meets a schema version above
// its binary's.
func (d *database) checkSchema(version int) error {
	if newest := d.newestSchema(); version > newest {
		return &controlstore.HaltError{
			Reason: controlstore.HaltVersion,
			Err:    fmt.Errorf("the schema of the database is in version %d, above this binary's %d", version, newest),
		}
	}
	return nil
}

// setUpLock is the advisory lock that whoever creates the tables holds:
// "ruralz" in ASCII, and 1.
const setUpLock int64 = 0x7275_7261_6c7a_0001

// errSettingUp reports a database that another process sets up.
var errSettingUp = errors.New("another replica sets the database up at this moment")

// errOccupied reports a schema that the driver must not touch.
var errOccupied = errors.New("the schema ruralz of the database holds other tables than those of a Control Store, which needs it empty, or missing")

// setUp implements tables.
func (d *database) setUp(ctx context.Context, newStore string) (string, error) {
	store, err := d.deployed(ctx)
	if newStore == "" || !errors.Is(err, errNoDeployment) {
		return store, err
	}
	err = d.transact(ctx, d.short, func(tx pgx.Tx) (bool, error) {
		there, err := d.prepare(ctx, tx)
		if err != nil {
			return false, err
		}
		if there {
			// Another replica was faster.
			return false, nil
		}
		store = newStore
		return true, d.create(ctx, tx, newStore, d.newestSchema(), position{Digest: chainStart(newStore)})
	})
	if err != nil {
		return "", err
	}
	if store == "" {
		return d.deployed(ctx)
	}
	return store, nil
}

// deployed returns the ID of the deployment that the database holds.
func (d *database) deployed(ctx context.Context) (string, error) {
	// A query of a table that is missing would be an error in the server's log.
	var there bool
	if _, err := d.row(ctx, d.refused, []any{&there},
		`SELECT to_regclass('ruralz.schema_version') IS NOT NULL AND to_regclass('ruralz.deployment') IS NOT NULL`); err != nil {
		return "", err
	}
	if !there {
		return "", errNoDeployment
	}
	var store string
	var version int
	found, err := d.row(ctx, d.refused, []any{&version, &store},
		`SELECT v.version, d.store_id FROM ruralz.schema_version v, ruralz.deployment d`)
	if err != nil {
		return "", err
	}
	if !found {
		return "", errNoDeployment
	}
	if err := d.checkSchema(version); err != nil {
		return "", err
	}
	return store, nil
}

// prepare locks the setting up of the database, and creates the schema ruralz
// where it is missing. It reports whether the database has a deployment.
func (d *database) prepare(ctx context.Context, tx pgx.Tx) (bool, error) {
	var locked, schema, deployment, others bool
	var user string
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, setUpLock).Scan(&locked); err != nil {
		return false, err
	}
	if !locked {
		return false, told{errSettingUp}
	}
	if err := tx.QueryRow(ctx, `SELECT to_regnamespace('ruralz') IS NOT NULL, to_regclass('ruralz.deployment') IS NOT NULL,
		EXISTS (SELECT FROM pg_class WHERE relnamespace = to_regnamespace('ruralz')), quote_ident(current_user)`,
	).Scan(&schema, &deployment, &others, &user); err != nil {
		return false, err
	}
	if deployment {
		var rows int
		err := tx.QueryRow(ctx, `SELECT count(*) FROM ruralz.deployment`).Scan(&rows)
		if err != nil || rows > 0 {
			return rows > 0, err
		}
	}
	if others {
		return false, told{errOccupied}
	}
	if schema {
		return false, nil
	}
	_, err := tx.Exec(ctx, `CREATE SCHEMA ruralz`)
	if pgCode(err) == codeNoPrivilege {
		return false, told{fmt.Errorf("the user of the database may not create the schema ruralz: "+
			"have its owner run CREATE SCHEMA ruralz AUTHORIZATION %s", user)}
	}
	return false, err
}

// create makes the tables in the schema version, and the deployment store in
// them, whose log ends at head.
func (d *database) create(ctx context.Context, tx pgx.Tx, store string, version int, head position) error {
	if err := d.migrate(ctx, tx, 0, version); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ruralz.schema_version (version) VALUES ($1)`, version); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO ruralz.deployment (store_id, term, head_index, head_digest) VALUES ($1, 0, $2, $3)`,
		store, head.Index, head.Digest[:])
	return err
}

// migrateTo brings the tables to the schema version to, unless they are in it
// already.
func (d *database) migrateTo(ctx context.Context, tx pgx.Tx, to int) error {
	var from int
	if err := tx.QueryRow(ctx, `SELECT version FROM ruralz.schema_version FOR UPDATE`).Scan(&from); err != nil || from >= to {
		return err
	}
	if err := d.migrate(ctx, tx, from, to); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE ruralz.schema_version SET version = $1`, to)
	return err
}

// migrate runs the migrations of the schema versions after from, up to to.
func (d *database) migrate(ctx context.Context, tx pgx.Tx, from, to int) error {
	for _, m := range d.migrations {
		if m.version <= from || m.version > to {
			continue
		}
		for _, statement := range m.up {
			if _, err := tx.Exec(ctx, statement); err != nil {
				return err
			}
		}
	}
	return nil
}

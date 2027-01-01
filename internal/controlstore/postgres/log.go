// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// toDigest returns the digest in a column of the database.
func toDigest(b []byte) (d controlstore.Digest, err error) {
	if len(b) != len(d) {
		return d, told{fmt.Errorf("the database holds a digest of %d bytes", len(b))}
	}
	copy(d[:], b)
	return d, nil
}

// observe implements tables. The database's clock is read after its tables,
// so the lease looks a little older than it is, and never younger.
func (d *database) observe(ctx context.Context, after uint64) (observation, error) {
	c, err := d.short.Acquire(ctx)
	if err != nil {
		return observation{}, d.refused(ctx, err)
	}
	defer c.Release()
	rows, err := c.Query(ctx, `
		SELECT v.version, coalesce(current_setting('ruralz.session', true), ''), d.store_id,
			d.term, d.renewals, d.holder, d.address, d.process, d.key_id,
			coalesce(extract(epoch FROM clock_timestamp() - d.renewed_at) * 1000000, 0)::bigint,
			coalesce(extract(epoch FROM greatest(d.expires_at, d.successor_until) - d.renewed_at) * 1000000, 0)::bigint,
			coalesce(extract(epoch FROM d.expires_at - clock_timestamp()) * 1000000, 0)::bigint,
			d.successor, coalesce(extract(epoch FROM d.successor_until - clock_timestamp()) * 1000000, 0)::bigint,
			d.head_index, d.head_digest, coalesce((SELECT max(s.index) FROM ruralz.snapshot s), 0),
			e.index, e.term, e.term_id, e.kind, e.digest, e.data
		FROM ruralz.schema_version v CROSS JOIN ruralz.deployment d LEFT JOIN (
			SELECT index, term, term_id, kind, digest, data,
				row_number() OVER (ORDER BY index) AS number, sum(octet_length(data)) OVER (ORDER BY index) AS size
			FROM ruralz.entry WHERE index > $1 ORDER BY index LIMIT $2
		) e ON e.number = 1 OR e.size <= $3
		ORDER BY e.index`, after, observedEntries, observedBytes)
	if err != nil {
		return observation{}, d.reading(ctx, err)
	}
	defer rows.Close()
	var o observation
	for rows.Next() {
		if err := d.scanObservation(rows, &o); err != nil {
			return observation{}, d.reading(ctx, err)
		}
	}
	if err := rows.Err(); err != nil {
		return observation{}, d.reading(ctx, err)
	}
	if o.StoreID == "" {
		return observation{}, errNoDeployment
	}
	return o, nil
}

// scanObservation adds one row to o: the deployment, and an entry, if any.
func (d *database) scanObservation(rows pgx.Rows, o *observation) error {
	var (
		version                         int
		session                         string
		age, whole, left, successorLeft int64
		head, digest, data              []byte
		index, term                     *uint64
		termID                          *string
		kind                            *int16
	)
	if err := rows.Scan(&version, &session, &o.StoreID,
		&o.Lease.Term, &o.Lease.Renewals, &o.Lease.Holder, &o.Lease.Address, &o.Lease.Process, &o.Lease.Key,
		&age, &whole, &left, &o.Lease.Successor, &successorLeft,
		&o.Head.Index, &head, &o.Snapshot,
		&index, &term, &termID, &kind, &digest, &data); err != nil {
		return err
	}
	if err := d.checkSchema(version); err != nil {
		return err
	}
	if session != d.session {
		return told{errOtherSession}
	}
	o.Lease.Age, o.Lease.For, o.Lease.Left = time.Duration(age)*time.Microsecond, time.Duration(whole)*time.Microsecond, time.Duration(left)*time.Microsecond
	if o.Lease.SuccessorLeft = time.Duration(successorLeft) * time.Microsecond; successorLeft <= 0 {
		o.Lease.Successor, o.Lease.SuccessorLeft = "", 0
	}
	var err error
	if o.Head.Digest, err = toDigest(head); err != nil || index == nil {
		return err
	}
	e := entry{Index: *index, Term: *term, TermID: *termID, Kind: entryKind(*kind), Data: data}
	if e.Digest, err = toDigest(digest); err != nil {
		return err
	}
	o.Entries = append(o.Entries, e)
	return nil
}

// reading returns the error of a transaction that only read. A statement that
// does not fit the tables says that a newer binary changed them.
func (d *database) reading(ctx context.Context, err error) error {
	if code := pgCode(err); len(code) == 5 && code[:2] == "42" && code != codeNoPrivilege && code != codeUnknownTable {
		if _, derr := d.deployed(ctx); isHalt(derr) {
			return derr
		}
	}
	return d.refused(ctx, err)
}

// trace implements tables.
func (d *database) trace(ctx context.Context, index uint64) (trace, error) {
	var tr trace
	var head, digest []byte
	var termID *string
	found, err := d.row(ctx, d.reading, []any{&tr.Head.Index, &head, &digest, &termID}, `
		SELECT d.head_index, d.head_digest,
			coalesce(
				(SELECT e.digest FROM ruralz.entry e WHERE e.index = $1),
				CASE WHEN d.head_index = $1 THEN d.head_digest END,
				(SELECT s.digest FROM ruralz.snapshot s WHERE s.index = $1)),
			(SELECT t.id FROM ruralz.term t WHERE t.start_index < $1 ORDER BY t.term DESC LIMIT 1)
		FROM ruralz.deployment d`, index)
	switch {
	case err != nil:
		return trace{}, err
	case !found:
		return trace{}, errNoDeployment
	}
	if tr.Head.Digest, err = toDigest(head); err != nil {
		return trace{}, d.refused(ctx, err)
	}
	if index == 0 || index > tr.Head.Index {
		return tr, nil
	}
	if digest != nil {
		if tr.Digest, err = toDigest(digest); err != nil {
			return trace{}, d.refused(ctx, err)
		}
		tr.Known = true
	}
	if termID != nil {
		tr.TermID = *termID
	}
	return tr, nil
}

// take implements tables. A claim waits for the transaction of a leader that
// is under way, and then looks at the row again as that left it. With the term
// go those that wrote no entry that is left.
func (d *database) take(ctx context.Context, c claim) (uint64, error) {
	var term uint64
	_, err := d.row(ctx, d.ended, []any{&term}, `
		WITH taken AS (
			UPDATE ruralz.deployment SET term = greatest(term, $1) + 1, holder = $2, address = $3, process = $4, key_id = $5,
				renewals = renewals + 1, renewed_at = clock_timestamp(), expires_at = clock_timestamp() + $6 * interval '1 microsecond',
				successor = '', successor_until = NULL
			WHERE head_index = $7 AND head_digest = $8 AND (process = $4
				OR (process = '' OR expires_at <= clock_timestamp() OR $9 AND holder = $2)
					AND (successor IN ('', $2) OR successor_until <= clock_timestamp())
				OR $12::bigint <> 0 AND renewals = $12)
			RETURNING term, head_index
		), gone AS (
			DELETE FROM ruralz.term t USING taken WHERE t.start_index >= taken.head_index OR t.term <= taken.term - $10
		), begun AS (
			INSERT INTO ruralz.term (term, id, holder, start_index) SELECT term, $11, $2, head_index FROM taken
		)
		SELECT term FROM taken`,
		c.Above, string(c.ID), c.Address, c.Process, c.Key, microseconds(c.For),
		c.Applied.Index, c.Applied.Digest[:], c.Own, keptTerms, c.TermID, c.Outlived)
	return term, err
}

// renew implements tables.
func (d *database) renew(ctx context.Context, l lease) (bool, error) {
	n, err := d.exec(ctx, d.short, `
		UPDATE ruralz.deployment SET
			renewals = renewals + 1, renewed_at = clock_timestamp(), expires_at = clock_timestamp() + $1 * interval '1 microsecond'
		WHERE process = $2 AND term = $3 AND expires_at > clock_timestamp() AND head_index = $4 AND head_digest = $5`,
		microseconds(l.For), l.Process, l.Term, l.Head.Index, l.Head.Digest[:])
	return n > 0, err
}

// appending adds the entries of one term to the log, when the lease is held.
const appending = `
	WITH held AS (
		UPDATE ruralz.deployment SET
			renewals = renewals + 1, renewed_at = clock_timestamp(), expires_at = clock_timestamp() + $1 * interval '1 microsecond',
			head_index = $6, head_digest = $7
		WHERE process = $2 AND term = $3 AND expires_at > clock_timestamp() AND head_index = $4 AND head_digest = $5
		RETURNING term
	)
	INSERT INTO ruralz.entry (index, term, term_id, kind, digest, data)
	SELECT e.index, held.term, $8, e.kind, e.digest, e.data
	FROM held CROSS JOIN unnest($9::bigint[], $10::smallint[], $11::bytea[], $12::bytea[]) AS e (index, kind, digest, data)`

// append implements tables. Whoever wants the lease waits for the row that
// this transaction locks, so an entry commits under the lease or not at all.
func (d *database) append(ctx context.Context, l lease, entries []entry, toSchema int) (bool, error) {
	last := entries[len(entries)-1]
	indexes, kinds := make([]uint64, len(entries)), make([]int16, len(entries))
	digests, data := make([][]byte, len(entries)), make([][]byte, len(entries))
	for i, e := range entries {
		indexes[i], kinds[i], digests[i], data[i] = e.Index, int16(e.Kind), e.Digest[:], e.Data
	}
	args := []any{microseconds(l.For), l.Process, l.Term, l.Head.Index, l.Head.Digest[:], last.Index, last.Digest[:], last.TermID, indexes, kinds, digests, data}
	var added int64
	var err error
	if toSchema == 0 {
		added, err = d.exec(ctx, d.short, appending, args...)
	} else {
		err = d.transact(ctx, d.short, func(tx pgx.Tx) (bool, error) {
			tag, err := tx.Exec(ctx, appending, args...)
			if added = tag.RowsAffected(); err != nil || added == 0 {
				return false, err
			}
			return true, d.migrateTo(ctx, tx, toSchema)
		})
	}
	var refused *refusedError
	if errors.As(err, &refused) && refused.code == codeDuplicate {
		return false, wentBack("the log of the database ends at entry %d, but holds entries after it", l.Head.Index)
	}
	return err == nil && added > 0, err
}

// settle implements tables.
func (d *database) settle(ctx context.Context, l lease, termID string) (uint64, position, error) {
	var term uint64
	var head position
	var digest []byte
	found, err := d.row(ctx, d.ended, []any{&term, &head.Index, &digest}, `
		WITH taken AS (
			UPDATE ruralz.deployment SET term = term + 1,
				renewals = renewals + 1, renewed_at = clock_timestamp(), expires_at = clock_timestamp() + $1 * interval '1 microsecond'
			WHERE process = $2
			RETURNING term, holder, head_index, head_digest
		), gone AS (
			DELETE FROM ruralz.term t USING taken WHERE t.start_index >= taken.head_index OR t.term <= taken.term - $3
		), begun AS (
			INSERT INTO ruralz.term (term, id, holder, start_index) SELECT term, $4, holder, head_index FROM taken
		)
		SELECT term, head_index, head_digest FROM taken`, microseconds(l.For), l.Process, keptTerms, termID)
	if err != nil || !found {
		return 0, position{}, err
	}
	if head.Digest, err = toDigest(digest); err != nil {
		return 0, position{}, d.refused(ctx, err)
	}
	return term, head, nil
}

// release implements tables.
func (d *database) release(ctx context.Context, l lease, successor controlstore.ServerID, reserved time.Duration) error {
	_, err := d.exec(ctx, d.short, `
		UPDATE ruralz.deployment SET holder = '', address = '', process = '', key_id = '',
			renewals = renewals + 1, renewed_at = clock_timestamp(), expires_at = clock_timestamp(),
			successor = $3, successor_until = CASE WHEN $3 <> '' THEN clock_timestamp() + $4 * interval '1 microsecond' END
		WHERE process = $1 AND term = $2`, l.Process, l.Term, string(successor), microseconds(reserved))
	return err
}

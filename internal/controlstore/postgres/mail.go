// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The notifications go to one channel of the database, ruralz. Their payload
// is the process that has letters, or logPayload, which is none.
const logPayload = "log"

// notify implements tables. It is no part of an append: a transaction that
// notifies keeps every other one that does from committing meanwhile, and an
// append waits for the disk.
func (d *database) notify(ctx context.Context) error {
	_, err := d.exec(ctx, d.short, `SELECT pg_notify('ruralz', $1)`, logPayload)
	return err
}

// post implements tables.
func (d *database) post(ctx context.Context, ls []letter) error {
	n := len(ls)
	to, from, senders, keys := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	types, ids, bodies := make([]string, n), make([]string, n), make([][]byte, n)
	numbers, seqs := make([]uint64, n), make([]uint64, n)
	var recipients []string
	for i, l := range ls {
		to[i], from[i], senders[i], keys[i], numbers[i] = l.To, l.From, string(l.Sender), l.Key, l.Number
		types[i], ids[i], seqs[i], bodies[i] = l.Type, l.ID, l.Seq, l.Body
		if !slices.Contains(recipients, l.To) {
			recipients = append(recipients, l.To)
		}
	}
	_, err := d.exec(ctx, d.short, `
		WITH posted AS (
			INSERT INTO ruralz.mail (recipient, sender, server_id, key_id, number, type, request, seq, body)
			SELECT l.recipient, l.sender, l.server_id, l.key_id, l.number, l.type, l.request, l.seq, l.body
			FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::bigint[], $6::text[], $7::text[], $8::bigint[], $9::bytea[])
				WITH ORDINALITY AS l (recipient, sender, server_id, key_id, number, type, request, seq, body, place)
			ORDER BY l.place
		)
		SELECT pg_notify('ruralz', r.recipient) FROM unnest($10::text[]) AS r (recipient)`,
		to, from, senders, keys, numbers, types, ids, seqs, bodies, recipients)
	return err
}

// dropMail implements tables.
func (d *database) dropMail(ctx context.Context, process string) error {
	_, err := d.exec(ctx, d.short, `DELETE FROM ruralz.mail WHERE recipient = $1`, process)
	return err
}

// dropOldMail implements tables.
func (d *database) dropOldMail(ctx context.Context, age time.Duration) error {
	ctx, _, cancel := d.watched(ctx)
	defer cancel()
	_, err := d.exec(ctx, d.bulk, `
		DELETE FROM ruralz.mail WHERE sent_at < clock_timestamp() - $1 * interval '1 microsecond' OR sent_at > clock_timestamp() + $1 * interval '1 microsecond'`,
		microseconds(age))
	return err
}

// box is an open mailbox: a connection that listens.
type box struct {
	d       *database
	c       *pgxpool.Conn
	process string
}

// mailbox implements tables.
func (d *database) mailbox(ctx context.Context, process string) (mailbox, error) {
	c, err := d.short.Acquire(ctx)
	if err != nil {
		return nil, d.refused(ctx, err)
	}
	b := &box{d: d, c: c, process: process}
	if _, err := c.Exec(ctx, `LISTEN ruralz`); err != nil {
		b.close() //nolint:contextcheck // It closes the connection also when ctx is over.
		return nil, d.refused(ctx, err)
	}
	return b, nil
}

// take implements mailbox.
func (b *box) take(ctx context.Context) ([]letter, error) {
	rows, err := b.c.Query(ctx, `
		DELETE FROM ruralz.mail WHERE id = ANY (ARRAY(SELECT id FROM ruralz.mail WHERE recipient = $1 ORDER BY id LIMIT $2))
		RETURNING id, recipient, sender, server_id, key_id, number, type, request, seq, body`, b.process, takenLetters)
	if err != nil {
		return nil, b.d.refused(ctx, err)
	}
	defer rows.Close()
	type taken struct {
		id int64
		letter
	}
	var all []taken
	for rows.Next() {
		var l taken
		if err := rows.Scan(&l.id, &l.To, &l.From, &l.Sender, &l.Key, &l.Number, &l.Type, &l.ID, &l.Seq, &l.Body); err != nil {
			return nil, b.d.refused(ctx, err)
		}
		all = append(all, l)
	}
	if err := rows.Err(); err != nil {
		return nil, b.d.refused(ctx, err)
	}
	slices.SortFunc(all, func(x, y taken) int { return cmp.Compare(x.id, y.id) })
	letters := make([]letter, len(all))
	for i, l := range all {
		letters[i] = l.letter
	}
	return letters, nil
}

// wait implements mailbox.
func (b *box) wait(ctx context.Context, d time.Duration) (notice, error) {
	wctx, cancel := boundedBy(ctx, b.d.clk, d)
	defer cancel()
	n, err := b.c.Conn().WaitForNotification(wctx)
	switch {
	case err != nil && ctx.Err() == nil && errors.Is(context.Cause(wctx), errTookTooLong) && !b.c.Conn().IsClosed():
		return noticeNone, nil
	case err != nil:
		return noticeNone, b.d.refused(ctx, err)
	case n.Payload == logPayload:
		return noticeLog, nil
	case n.Payload == b.process:
		return noticeMail, nil
	default:
		return noticeOther, nil
	}
}

// close implements mailbox. The connection listens, so it ends here.
func (b *box) close() {
	ctx, cancel := boundedBy(context.Background(), b.d.clk, closePatience)
	defer cancel()
	_ = b.c.Conn().Close(ctx)
	b.c.Release()
}

// Compile-time check of the contract.
var _ mailbox = (*box)(nil)

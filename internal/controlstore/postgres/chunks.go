// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// chunkBytes is how much of a snapshot or of an object one row holds (target).
const chunkBytes = 1 << 20

// sweptObjects bounds the objects that one transaction removes (target).
const sweptObjects = 64

// chunkWriter is the rows of r: its bytes in chunks, each behind the key of
// what they belong to and its number, from one on.
type chunkWriter struct {
	key any
	r   io.Reader
	// step is called for each chunk.
	step func()

	buf    []byte
	number int32
	size   int64
	err    error
}

// Next implements pgx.CopyFromSource.
func (w *chunkWriter) Next() bool {
	if w.buf == nil {
		w.buf = make([]byte, chunkBytes)
	}
	n, err := io.ReadFull(w.r, w.buf[:chunkBytes])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		w.err = told{err}
		return false
	}
	if n == 0 {
		return false
	}
	w.step()
	w.buf = w.buf[:n]
	w.number++
	w.size += int64(n)
	return true
}

// Values implements pgx.CopyFromSource.
func (w *chunkWriter) Values() ([]any, error) { return []any{w.key, w.number, w.buf}, nil }

// Err implements pgx.CopyFromSource.
func (w *chunkWriter) Err() error { return w.err }

// copyTo writes the rows to the columns key, number and data of a table.
func (w *chunkWriter) copyTo(ctx context.Context, tx pgx.Tx, table, key string) error {
	_, err := tx.CopyFrom(ctx, pgx.Identifier{"ruralz", table}, []string{key, "number", "data"}, w)
	if w.err != nil {
		// The server calls off what it was told to, and says no more than that.
		return w.err
	}
	return err
}

// chunkReader is the bytes of the chunks that rows hold, one in a row, in
// order. Rows are at the first one, which is empty when there is no chunk.
type chunkReader struct {
	rows pgx.Rows
	// scan returns the chunk in the current row.
	scan func() (number int32, data []byte, err error)
	// step is called for each chunk.
	step func()
	// chunks and size are what the rows have to hold.
	chunks int32
	size   int64

	number int32
	read   int64
	rest   []byte
	err    error
}

// Read implements io.Reader.
func (r *chunkReader) Read(p []byte) (int, error) {
	for len(r.rest) == 0 && r.err == nil {
		r.err = r.next()
	}
	if len(r.rest) == 0 {
		return 0, r.err
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

// next reads the next chunk, and returns io.EOF after the last one.
func (r *chunkReader) next() error {
	if r.number == r.chunks {
		more := r.rows.Next()
		if err := r.rows.Err(); err != nil {
			return err
		}
		if more || r.read != r.size {
			return told{fmt.Errorf("the database holds other chunks than the %d with %d bytes that it should", r.chunks, r.size)}
		}
		return io.EOF
	}
	if r.number > 0 && !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return told{fmt.Errorf("the database holds %d of %d chunks", r.number, r.chunks)}
	}
	number, data, err := r.scan()
	if err != nil {
		return err
	}
	if r.number++; number != r.number {
		return told{fmt.Errorf("the database lacks chunk %d of %d", r.number, r.chunks)}
	}
	r.step()
	r.rest = data
	r.read += int64(len(data))
	return nil
}

// chunked calls fn with the chunks that a query returns, whose last four
// columns are how many there are, their size together, and the number and the
// bytes of one of them, and whose other columns go into dest. It reports false
// when the query returns no row.
func (d *database) chunked(ctx context.Context, dest []any, fn func(*chunkReader) error, sql string, args ...any) (bool, error) {
	ctx, step, cancel := d.watched(ctx)
	defer cancel()
	c, err := d.bulk.Acquire(ctx)
	if err != nil {
		return false, d.refused(ctx, err)
	}
	defer c.Release()
	rows, err := c.Query(ctx, sql, args...)
	if err != nil {
		return false, d.reading(ctx, err)
	}
	defer rows.Close()
	// What is left unread then is not waited for.
	defer cancel()
	if !rows.Next() {
		return false, d.reading(ctx, rows.Err())
	}
	r := &chunkReader{rows: rows, step: step}
	r.scan = func() (int32, []byte, error) {
		var number *int32
		var data []byte
		if err := rows.Scan(append(dest[:len(dest):len(dest)], &r.chunks, &r.size, &number, &data)...); err != nil || number == nil {
			return 0, nil, err
		}
		return *number, data, nil
	}
	if _, _, err := r.scan(); err != nil {
		return false, d.reading(ctx, err)
	}
	if err = fn(r); err == nil {
		_, err = io.Copy(io.Discard, r)
	}
	if r.err != nil && !errors.Is(r.err, io.EOF) {
		return false, d.reading(ctx, r.err)
	}
	return true, err
}

// snapshot implements tables.
func (d *database) snapshot(ctx context.Context, fn func(snapshotRow, io.Reader) error) (bool, error) {
	var s snapshotRow
	var digest []byte
	return d.chunked(ctx, []any{&s.At.Index, &digest, &s.Term, &s.TermID}, func(r *chunkReader) error {
		var err error
		if s.At.Digest, err = toDigest(digest); err != nil {
			return err
		}
		return fn(s, r)
	}, `
		SELECT s.index, s.digest, s.term, s.term_id, s.chunks, s.size, k.number, k.data
		FROM ruralz.snapshot s LEFT JOIN ruralz.snapshot_chunk k ON k.index = s.index
		WHERE s.index = (SELECT max(n.index) FROM ruralz.snapshot n)
		ORDER BY k.number`)
}

// saveSnapshot implements tables.
func (d *database) saveSnapshot(ctx context.Context, s snapshotRow, body io.Reader, k keep) (uint64, error) {
	ctx, step, cancel := d.watched(ctx)
	defer cancel()
	var newest uint64
	err := d.transact(ctx, d.bulk, func(tx pgx.Tx) (bool, error) {
		var known bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM ruralz.entry WHERE index = $1 AND digest = $2)
					OR EXISTS (SELECT FROM ruralz.deployment WHERE head_index = $1 AND head_digest = $2)
					OR EXISTS (SELECT FROM ruralz.snapshot WHERE index = $1 AND digest = $2),
				coalesce((SELECT max(index) FROM ruralz.snapshot), 0)`, s.At.Index, s.At.Digest[:],
		).Scan(&known, &newest); err != nil || !known {
			newest = 0
			return false, err
		}
		if newest < s.At.Index {
			newest = s.At.Index
			if err := d.insertSnapshot(ctx, tx, s, &chunkWriter{key: s.At.Index, r: body, step: step}); err != nil {
				return false, err
			}
		}
		step()
		if _, err := tx.Exec(ctx, `DELETE FROM ruralz.snapshot WHERE index < $1`, newest); err != nil {
			return false, err
		}
		step()
		_, err := tx.Exec(ctx, `
			DELETE FROM ruralz.entry WHERE index <= (
				SELECT least($1, greatest($2, coalesce(max(e.index), 0))) FROM (
					SELECT index, row_number() OVER (ORDER BY index DESC) AS number, sum(octet_length(data)) OVER (ORDER BY index DESC) AS size
					FROM ruralz.entry WHERE index <= $1
				) e WHERE e.number > $3 OR e.size > $4)`, newest, k.After, k.Entries, k.Bytes)
		step()
		return err == nil, err
	})
	if err != nil {
		return 0, err
	}
	return newest, nil
}

// insertSnapshot stores the snapshot s with the chunks w. Another leader that
// stored it at the same moment stored the same.
func (d *database) insertSnapshot(ctx context.Context, tx pgx.Tx, s snapshotRow, w *chunkWriter) error {
	tag, err := tx.Exec(ctx, `
		INSERT INTO ruralz.snapshot (index, digest, term, term_id, size, chunks) VALUES ($1, $2, $3, $4, 0, 0) ON CONFLICT DO NOTHING`,
		s.At.Index, s.At.Digest[:], s.Term, s.TermID)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	if err := w.copyTo(ctx, tx, "snapshot_chunk", "index"); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE ruralz.snapshot SET size = $2, chunks = $3 WHERE index = $1`, s.At.Index, w.size, w.number)
	return err
}

// putContent implements tables.
func (d *database) putContent(ctx context.Context, dg controlstore.Digest, o controlstore.Object) error {
	ctx, step, cancel := d.watched(ctx)
	defer cancel()
	for {
		n, err := d.exec(ctx, d.bulk, `UPDATE ruralz.content SET unreferenced_since = NULL WHERE digest = $1`, dg[:])
		if err != nil || n > 0 {
			return err
		}
		step()
		var stored bool
		err = d.transact(ctx, d.bulk, func(tx pgx.Tx) (bool, error) {
			stored, err = insertContent(ctx, tx, dg, o, step)
			return stored, err
		})
		if err != nil || stored {
			return err
		}
		// Somebody else stored it at the same moment.
	}
}

// insertContent stores an object, and reports false when the database has it.
func insertContent(ctx context.Context, tx pgx.Tx, dg controlstore.Digest, o controlstore.Object, step func()) (bool, error) {
	tag, err := tx.Exec(ctx, `
		INSERT INTO ruralz.content (digest, kind, format, size, chunks) VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
		dg[:], o.Kind.String(), o.Format, len(o.Data), (len(o.Data)+chunkBytes-1)/chunkBytes)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	w := &chunkWriter{key: dg[:], r: bytes.NewReader(o.Data), step: step}
	return true, w.copyTo(ctx, tx, "content_chunk", "digest")
}

// content implements tables.
func (d *database) content(ctx context.Context, dg controlstore.Digest) (controlstore.Object, error) {
	var o controlstore.Object
	var kind string
	found, err := d.chunked(ctx, []any{&kind, &o.Format}, func(r *chunkReader) error {
		var b bytes.Buffer
		b.Grow(int(min(max(r.size, 0), observedBytes)))
		_, err := b.ReadFrom(r)
		o.Data = b.Bytes()
		return err
	}, `
		SELECT c.kind, c.format, c.chunks, c.size, k.number, k.data
		FROM ruralz.content c LEFT JOIN ruralz.content_chunk k ON k.digest = c.digest
		WHERE c.digest = $1 ORDER BY k.number`, dg[:])
	switch {
	case err != nil:
		return controlstore.Object{}, err
	case !found:
		return controlstore.Object{}, fmt.Errorf("%w: content %s", controlstore.ErrNotFound, dg)
	}
	if err := o.Kind.UnmarshalText([]byte(kind)); err != nil {
		return controlstore.Object{}, err
	}
	return o, nil
}

// sweepContent implements tables. An object that somebody stores again while
// it is being removed is not removed, or is stored after that.
func (d *database) sweepContent(ctx context.Context, referenced []controlstore.Digest, grace time.Duration) (int, error) {
	ctx, step, cancel := d.watched(ctx)
	defer cancel()
	digests := make([][]byte, len(referenced))
	for i := range referenced {
		digests[i] = referenced[i][:]
	}
	if _, err := d.exec(ctx, d.bulk, `
		UPDATE ruralz.content SET unreferenced_since = NULL WHERE unreferenced_since IS NOT NULL AND digest = ANY($1)`, digests); err != nil {
		return 0, err
	}
	removed := 0
	for {
		step()
		n, err := d.exec(ctx, d.bulk, `
			DELETE FROM ruralz.content WHERE unreferenced_since <= clock_timestamp() - $1 * interval '1 microsecond' AND digest IN (
				SELECT digest FROM ruralz.content WHERE unreferenced_since <= clock_timestamp() - $1 * interval '1 microsecond' LIMIT $2)`,
			microseconds(grace), sweptObjects)
		if err != nil {
			return removed, err
		}
		if removed += int(n); n < sweptObjects {
			break
		}
	}
	step()
	_, err := d.exec(ctx, d.bulk, `
		UPDATE ruralz.content SET unreferenced_since = clock_timestamp() WHERE unreferenced_since IS NULL AND digest <> ALL($1)`, digests)
	return removed, err
}

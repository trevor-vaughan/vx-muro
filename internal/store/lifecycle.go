package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// reactivates reports whether a facts or catalog command produced at ts
// reactivates a host with the given deactivated_at and expired_at, following
// OpenVoxDB maybe-activate-node!: neither may be after ts, and at least one
// must be before it.
func reactivates(deactivated, expired sql.NullInt64, ts int64) bool {
	if (deactivated.Valid && deactivated.Int64 > ts) || (expired.Valid && expired.Int64 > ts) {
		return false
	}
	return (deactivated.Valid && deactivated.Int64 < ts) || (expired.Valid && expired.Int64 < ts)
}

// activate applies reactivates to the host's stored status, clearing both
// deactivated_at and expired_at when the command at ts reactivates it. active
// is the host's state afterwards; reactivated is true when this call cleared
// the status, meaning the export index dropped the host's exports earlier.
// It stages the host's state in h, which covers a host the command has just
// created as well as a reactivation.
func activate(ctx context.Context, tx *sql.Tx, h *holders, hostID int64, certname string, deactivated, expired sql.NullInt64, ts int64) (active, reactivated bool, err error) {
	switch {
	case !deactivated.Valid && !expired.Valid:
		active = true
	case reactivates(deactivated, expired, ts):
		if _, err := tx.ExecContext(ctx, `UPDATE hosts SET deactivated_at = NULL, expired_at = NULL WHERE certname = ?`, certname); err != nil {
			return false, false, err
		}
		active, reactivated = true, true
	}
	h.setHost(hostID, certname, active)
	return active, reactivated, nil
}

// Deactivate records d.ProducerTimestamp as the host's deactivated_at, as
// OpenVoxDB deactivate-node! does: not when the host has facts or a catalog
// produced after it, or a later deactivation; the result then says it was not
// Applied. An equal deactivation is a redelivery: Applied, with nothing to
// write. An unknown host gets a row holding only the deactivation (and
// last_seen), as OpenVoxDB records one, so facts or a catalog produced
// before the deactivation but delivered after it cannot make the host
// active; the row is purged after node_purge_ttl like any deactivated
// host's. after (if non-nil) runs post-commit on the writer goroutine only
// when the deactivation was recorded. The result comes with ErrAfterPanicked
// too, the command having committed.
func (s *Store) Deactivate(ctx context.Context, deadline time.Time, d wire.Deactivate, after func(certname string)) (CommandResult, error) {
	ts := d.ProducerTimestamp.UnixMilli()
	// As in ReplaceFacts, res is read only once the writer has answered.
	var res CommandResult
	err := s.submitCommand(ctx, deadline, int64(len(d.Certname)), func(ctx context.Context, tx *sql.Tx) (func(), error) {
		res = commandResult(ts)
		var hostID int64
		var factsTS, catalogTS, deactivated sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT id, facts_producer_ts, catalog_producer_ts, deactivated_at FROM hosts WHERE certname = ?`,
			d.Certname).Scan(&hostID, &factsTS, &catalogTS, &deactivated)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			res.Inserted = true
			if err := tx.QueryRowContext(ctx, `INSERT INTO hosts (certname, last_seen, deactivated_at) VALUES (?, ?, ?) RETURNING id`,
				d.Certname, time.Now().UnixMilli(), ts).Scan(&hostID); err != nil {
				return nil, err
			}
		case err != nil:
			return nil, err
		case (factsTS.Valid && factsTS.Int64 > ts) || (catalogTS.Valid && catalogTS.Int64 > ts) ||
			(deactivated.Valid && deactivated.Int64 > ts):
			newest := ts // one of them is newer
			for _, stored := range []sql.NullInt64{factsTS, catalogTS, deactivated} {
				if stored.Valid {
					newest = max(newest, stored.Int64)
				}
			}
			res.StoredProducerTimestamp = time.UnixMilli(newest).UTC()
			return nil, nil
		case deactivated.Valid && deactivated.Int64 == ts:
			res.Applied = true
			return nil, nil
		default:
			if _, err := tx.ExecContext(ctx, `UPDATE hosts SET deactivated_at = ? WHERE certname = ?`, ts, d.Certname); err != nil {
				return nil, err
			}
		}
		res.Applied = true
		s.holders.setHost(hostID, d.Certname, false)
		if after == nil {
			return nil, nil
		}
		return func() { after(d.Certname) }, nil
	})
	if err != nil && !errors.Is(err, ErrAfterPanicked) {
		return CommandResult{}, err
	}
	return res, err
}

// Expire sets expired_at = now on every active host whose last_seen is
// before now-nodeTTL. after (if non-nil) runs post-commit on the writer
// goroutine with the certnames expired, sorted. It is one cheap UPDATE, kept
// apart from Purge so expiry commits even when purging falls behind.
func (s *Store) Expire(ctx context.Context, deadline time.Time, now time.Time, nodeTTL time.Duration, after func(expired []string)) error {
	return s.Submit(ctx, deadline, func(ctx context.Context, tx *sql.Tx) (func(), error) {
		rows, err := tx.QueryContext(ctx, `
			UPDATE hosts SET expired_at = ?
			WHERE deactivated_at IS NULL AND expired_at IS NULL AND last_seen < ?
			RETURNING id, certname`, now.UnixMilli(), now.Add(-nodeTTL).UnixMilli())
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
		var expired []string
		for rows.Next() {
			var id int64
			var certname string
			if err := rows.Scan(&id, &certname); err != nil {
				return nil, err
			}
			s.holders.setHost(id, certname, false)
			expired = append(expired, certname)
		}
		if err := rows.Err(); err != nil || after == nil {
			return nil, err
		}
		sort.Strings(expired)
		return func() { after(expired) }, nil
	})
}

// Batch sizes for Purge. Each batch is one transaction on the single writer,
// so they are small enough to commit well within write_timeout and let
// commands in between. A host batch ends at purgeHostBatch hosts or once its
// hosts' resource rows reach purgeRowBudget, whichever comes first; a host
// with more rows than the budget is purged alone. Deleting a host's rows is
// most of a batch's cost, and at all-collect-all scale one host holds tens of
// thousands of them, so counting hosts alone does not bound a batch.
const (
	purgeHostBatch = 100    // most hosts deleted, with all their rows, per transaction
	purgeRowBudget = 50_000 // most resource rows a batch of several hosts deletes
	purgeBodyBatch = 1000   // bodies examined (unreferenced ones deleted) per transaction
	purgeRefBatch  = 1000   // refs examined (unused ones deleted) per transaction
)

// Purge deletes, with all their rows, the hosts deactivated or expired before
// now-purgeTTL, then deletes the bodies no host references and the refs no
// body names. It works in
// batches, each its own transaction that must commit within timeout, until
// none remain; batches already committed stay committed if a later one
// fails. after (if non-nil) runs post-commit on the writer goroutine once per
// batch of hosts, with that batch's certnames, sorted.
func (s *Store) Purge(ctx context.Context, timeout time.Duration, now time.Time, purgeTTL time.Duration, after func(purged []string)) error {
	return s.purge(ctx, timeout, now, purgeTTL, purgeHostBatch, purgeRowBudget, purgeBodyBatch, purgeRefBatch, after)
}

func (s *Store) purge(ctx context.Context, timeout time.Duration, now time.Time, purgeTTL time.Duration, hostBatch int, rowBudget int64, bodyBatch, refBatch int, after func(purged []string)) error {
	purgeBefore := now.Add(-purgeTTL).UnixMilli()
	for more := true; more; {
		err := s.Submit(ctx, time.Now().Add(timeout), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			last, resources, rest, err := purgeBatch(ctx, tx, purgeBefore, hostBatch, rowBudget)
			more = rest
			if err != nil || last == "" {
				return nil, err
			}
			if err := stagePurge(ctx, tx, s.holders, purgeBefore, last); err != nil {
				return nil, err
			}
			// The hosts' rows go with them (ON DELETE CASCADE).
			purged, err := queryStrings(ctx, tx, `
				DELETE FROM hosts WHERE (deactivated_at < ?1 OR expired_at < ?1) AND certname <= ?2
				RETURNING certname`, purgeBefore, last)
			if err != nil {
				return nil, err
			}
			if err := moveResourceCount(ctx, tx, -resources); err != nil {
				return nil, err
			}
			return func() {
				s.resources.Add(-resources)
				s.digests.forget(purged)
				if after != nil {
					after(purged)
				}
			}, nil
		})
		if err != nil {
			return err
		}
	}
	// The body sweep walks bodies in digest order, resuming each batch after
	// the last digest the previous one examined, so each batch does bounded
	// work instead of rescanning the referenced bodies before the cursor.
	// The ref sweep does the same in id order.
	bodyCursor := []byte{}
	err := s.sweep(ctx, timeout, bodyBatch, func(ctx context.Context, tx *sql.Tx) (examined int, err error) {
		bodyCursor, examined, err = gcBodiesBatch(ctx, tx, s.known, s.holders, bodyCursor, bodyBatch)
		return examined, err
	})
	if err != nil {
		return err
	}
	var refCursor int64
	return s.sweep(ctx, timeout, refBatch, func(ctx context.Context, tx *sql.Tx) (examined int, err error) {
		refCursor, examined, err = gcRefsBatch(ctx, tx, s.known, refCursor, refBatch)
		return examined, err
	})
}

// sweep runs batch, each run its own write transaction that must commit
// within timeout, until a run examines fewer than limit rows.
func (s *Store) sweep(ctx context.Context, timeout time.Duration, limit int, batch func(ctx context.Context, tx *sql.Tx) (examined int, err error)) error {
	for {
		var examined int
		err := s.Submit(ctx, time.Now().Add(timeout), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			var err error
			examined, err = batch(ctx, tx)
			return nil, err
		})
		if err != nil {
			return err
		}
		if examined < limit {
			return nil
		}
	}
}

// gcBodiesQuery selects the ids and digests of the next ?2 bodies with
// digest > ?1, in digest order.
const gcBodiesQuery = `SELECT id, digest FROM bodies WHERE digest > ?1 ORDER BY digest LIMIT ?2`

// gcBodiesBatch examines the next limit bodies with digest > after (empty
// before the first batch, never nil: NULL would match nothing) and
// deletes those no host holds (h). It returns the last digest examined
// (after itself when none was) and how many were examined; fewer than limit
// means the sweep reached the end. It runs on the writer goroutine in a
// transaction of its own (Submit), so h holds every committed row and no
// other job's staged ones, and every catalog write goes through the same
// single writer, so no catalog can reference a body between the check and
// its deletion. A body that a catalog references or re-inserts between
// batches is either behind the cursor (not revisited this sweep) or ahead of
// it (checked again when reached). While h is unusable it deletes nothing
// and returns ErrHoldersUnavailable. It deletes the unheld bodies inListChunk
// to a statement; deleting bodies has the writer forget the rows it knows of
// (known).
func gcBodiesBatch(ctx context.Context, tx *sql.Tx, known *knownRows, h *holders, after []byte, limit int) (last []byte, examined int, err error) {
	var unheld []int64
	last = after
	err = queryEach(ctx, tx, gcBodiesQuery, []any{after, limit}, func(rows *sql.Rows) error {
		var id int64
		if err := rows.Scan(&id, &last); err != nil {
			return err
		}
		examined++
		n, err := h.count(id)
		if n == 0 && err == nil {
			unheld = append(unheld, id)
		}
		return err
	})
	if err != nil {
		return after, 0, err
	}
	for chunk := range slices.Chunk(unheld, inListChunk) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		del, err := tx.ExecContext(ctx, `DELETE FROM bodies WHERE id IN (?`+strings.Repeat(`,?`, len(chunk)-1)+`)`, args...)
		if err != nil {
			return after, 0, err
		}
		if err := forgetIfDeleted(del, known); err != nil {
			return after, 0, err
		}
	}
	return last, examined, nil
}

// gcRefsBatch is gcBodiesBatch for refs, in id order from after (0 before
// the first batch): it deletes the refs that no bodies row names, so it runs
// after the body sweep. Every host_resources row's body names the row's ref,
// so no row names such a ref either, and an edge joins two resources of its
// host's catalog, so no edge does; the same single-writer argument makes the
// check and delete safe against catalogs written between batches.
func gcRefsBatch(ctx context.Context, tx *sql.Tx, known *knownRows, after int64, limit int) (last int64, examined int, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT count(*), coalesce(max(id), ?1) FROM (
		  SELECT id FROM refs WHERE id > ?1 ORDER BY id LIMIT ?2)`, after, limit).Scan(&examined, &last)
	if err != nil || examined == 0 {
		return after, examined, err
	}
	del, err := tx.ExecContext(ctx, `
		DELETE FROM refs WHERE id > ?1 AND id <= ?2
		AND NOT EXISTS (SELECT 1 FROM bodies WHERE ref_id = refs.id)`, after, last)
	if err != nil {
		return after, 0, err
	}
	if err := forgetIfDeleted(del, known); err != nil {
		return after, 0, err
	}
	return last, examined, nil
}

// forgetIfDeleted has the writer forget the rows it knows of (knownRows)
// when del deleted any.
func forgetIfDeleted(del sql.Result, known *knownRows) error {
	n, err := del.RowsAffected()
	if err == nil && n > 0 {
		known.forget()
	}
	return err
}

// stagePurgeQuery selects the hosts deactivated or expired before ?1 with
// certnames up to ?2, each with the bodies its rows point at (one row with
// a NULL body for a host with none), in host id order.
const stagePurgeQuery = `
	SELECT h.id, hr.body_id FROM hosts h LEFT JOIN host_resources hr ON hr.host_id = h.id
	WHERE (h.deactivated_at < ?1 OR h.expired_at < ?1) AND h.certname <= ?2
	ORDER BY h.id`

// stagePurge stages in h the purge of the hosts that purge's DELETE is about
// to delete, with the bodies their rows point at, which the DELETE's
// cascade removes.
func stagePurge(ctx context.Context, tx *sql.Tx, h *holders, purgeBefore int64, last string) error {
	rows, err := tx.QueryContext(ctx, stagePurgeQuery, purgeBefore, last)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	host := int64(0)
	var bodies []int64
	for rows.Next() {
		var id int64
		var body sql.NullInt64
		if err := rows.Scan(&id, &body); err != nil {
			return err
		}
		if id != host && host != 0 {
			h.dropHost(host, bodies)
			bodies = nil
		}
		host = id
		if body.Valid {
			bodies = append(bodies, body.Int64)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if host != 0 {
		h.dropHost(host, bodies)
	}
	return nil
}

// purgeBatchQuery selects the hosts deactivated or expired before ?1, in
// certname order, each with its resource row count.
const purgeBatchQuery = `
	SELECT h.certname, (SELECT count(*) FROM host_resources hr WHERE hr.host_id = h.id)
	FROM hosts h WHERE h.deactivated_at < ?1 OR h.expired_at < ?1
	ORDER BY h.certname`

// purgeBatch chooses the next batch of hosts to purge: purgeable hosts in
// certname order, at most hostBatch of them, adding hosts while their
// resource rows total at most rowBudget (the first host is always taken).
// It returns the batch's last certname ("" when no host is purgeable), its
// resource row count, and whether purgeable hosts remain after it.
func purgeBatch(ctx context.Context, tx *sql.Tx, purgeBefore int64, hostBatch int, rowBudget int64) (last string, resources int64, more bool, err error) {
	rows, err := tx.QueryContext(ctx, purgeBatchQuery, purgeBefore)
	if err != nil {
		return "", 0, false, err
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	for n := 0; rows.Next(); n++ {
		var certname string
		var count int64
		if err := rows.Scan(&certname, &count); err != nil {
			return "", 0, false, err
		}
		if n == hostBatch || (n > 0 && resources+count > rowBudget) {
			return last, resources, true, nil
		}
		last, resources = certname, resources+count
	}
	return last, resources, false, rows.Err()
}

// queryStrings runs a query returning one text column and returns it sorted.
func queryStrings(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	out, err := scanStrings(rows)
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// exportedBodiesQuery selects every exported body's id and body, in (type,
// title) order. It reads the exported bodies through the partial index
// bodies_exported, not every body; Exports takes their holders from the
// holders index, as reading them from hosts would read every resource row,
// collected copies included, to find the few exported ones.
const exportedBodiesQuery = `
	SELECT b.id, b.body FROM bodies b CROSS JOIN refs r
	WHERE b.exported = 1 AND r.id = b.ref_id
	ORDER BY r.type, r.title`

// activeEnvironmentsQuery selects every active host's certname and catalog
// environment.
const activeEnvironmentsQuery = `
	SELECT certname, catalog_environment FROM hosts
	WHERE deactivated_at IS NULL AND expired_at IS NULL`

// hostExportsQuery selects one host's exported resources, reading that
// host's resource rows by certname rather than every exported body.
const hostExportsQuery = `
	SELECT h.certname, h.catalog_environment, b.body
	FROM hosts h
	JOIN host_resources hr ON hr.host_id = h.id
	JOIN bodies b ON b.id = hr.body_id
	JOIN refs r ON r.id = hr.ref_id
	WHERE b.exported = 1 AND h.deactivated_at IS NULL AND h.expired_at IS NULL
	  AND h.certname = ?
	ORDER BY r.type, r.title`

// Exports returns, for the export index to load, one delta per active (not
// deactivated, not expired) host that has exported resources: Upserts holds
// all of them, sorted by (type, title), and Deletes is empty. It reads the
// exported bodies and the active hosts' environments in one transaction,
// then each body's active holders from the holders index, and returns
// ErrHoldersUnavailable while that is unusable.
func (s *Store) Exports(ctx context.Context) (map[string]ExportDelta, error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	type exported struct {
		id   int64
		body string
	}
	var bodies []exported
	envs := map[string]string{}
	err = func() error {
		tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }() // read-only transaction: nothing to undo, only to end
		err = queryEach(ctx, tx, exportedBodiesQuery, nil, func(rows *sql.Rows) error {
			var e exported
			if err := rows.Scan(&e.id, &e.body); err != nil {
				return err
			}
			bodies = append(bodies, e)
			return nil
		})
		if err != nil {
			return err
		}
		return queryEach(ctx, tx, activeEnvironmentsQuery, nil, func(rows *sql.Rows) error {
			var certname string
			var env sql.NullString
			if err := rows.Scan(&certname, &env); err != nil {
				return err
			}
			envs[certname] = env.String
			return nil
		})
	}()
	if err != nil {
		return nil, err
	}
	out := map[string]ExportDelta{}
	for _, e := range bodies {
		var certnames []string
		if err := s.holders.each(e.id, "", true, func(c string) bool {
			certnames = append(certnames, c)
			return true
		}); err != nil {
			return nil, err
		}
		for _, certname := range certnames {
			env, ok := envs[certname]
			if !ok {
				continue // not active in the transaction's snapshot
			}
			if err := addExport(out, certname, env, e.body); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// hostExports is Exports for one host, read inside a write transaction. A host
// with no exports gets a delta with no upserts and its catalog environment.
func hostExports(ctx context.Context, tx *sql.Tx, certname string) (ExportDelta, error) {
	rows, err := tx.QueryContext(ctx, hostExportsQuery, certname)
	if err != nil {
		return ExportDelta{}, err
	}
	m, err := scanExports(rows)
	if err != nil {
		return ExportDelta{}, err
	}
	if d, ok := m[certname]; ok {
		return d, nil
	}
	var env sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT catalog_environment FROM hosts WHERE certname = ?`, certname).Scan(&env); err != nil {
		return ExportDelta{}, err
	}
	return ExportDelta{Certname: certname, Environment: env.String}, nil
}

// addExport decodes a stored export body and adds it to certname's delta in out.
func addExport(out map[string]ExportDelta, certname, env, body string) error {
	r, err := wire.DecodeResourceBody([]byte(body))
	if err != nil {
		return fmt.Errorf("stored export body for %s: %w", wire.Clip(certname), err)
	}
	d := out[certname]
	d.Certname, d.Environment = certname, env
	d.Upserts = append(d.Upserts, r)
	out[certname] = d
	return nil
}

// scanExports reads (certname, environment, body) rows into deltas and closes rows.
func scanExports(rows *sql.Rows) (map[string]ExportDelta, error) {
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	out := map[string]ExportDelta{}
	for rows.Next() {
		var certname, env, body string
		if err := rows.Scan(&certname, &env, &body); err != nil {
			return nil, err
		}
		if err := addExport(out, certname, env, body); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

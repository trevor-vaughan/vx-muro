package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// CommandResult is what became of a command. A command older than what is
// stored is not an error, but it is not applied either (no write).
type CommandResult struct {
	Applied bool
	// Inserted is true when the store had no row for the host before this
	// command.
	Inserted bool
	// ProducerTimestamp is the command's, and StoredProducerTimestamp, set
	// only when the command was not Applied, the newer one it lost to. Both
	// are UTC, to the millisecond, as stored.
	ProducerTimestamp, StoredProducerTimestamp time.Time
}

// commandResult is the CommandResult of a command produced at ts (Unix
// milliseconds) that has not been decided yet.
func commandResult(ts int64) CommandResult {
	return CommandResult{ProducerTimestamp: time.UnixMilli(ts).UTC()}
}

// ReplaceFacts stores f as the host's fact leaves, writing only the leaves
// that were added, changed or removed. Facts whose producer_timestamp is older
// than the stored facts' are not applied (the result says so). Applied
// facts reactivate a deactivated or expired host as OpenVoxDB does; after (if
// non-nil) then runs post-commit on the writer goroutine with all of the
// host's exports, which the export index dropped when the host went inactive.
func (s *Store) ReplaceFacts(ctx context.Context, deadline time.Time, f wire.Facts, after func(ExportDelta)) (CommandResult, error) {
	producerTS := f.ProducerTimestamp.UnixMilli()
	var size int64
	for path, value := range f.Leaves {
		size += int64(len(path) + len(value))
	}

	// res is read only once the writer has answered: when the caller gives
	// up (write_timeout) it may still be running this job.
	var res CommandResult
	err := s.submitCommand(ctx, deadline, size, func(ctx context.Context, tx *sql.Tx) (func(), error) {
		res = commandResult(producerTS)
		var hostID int64
		var stored, deactivated, expired sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT id, facts_producer_ts, deactivated_at, expired_at FROM hosts WHERE certname = ?`,
			f.Certname).Scan(&hostID, &stored, &deactivated, &expired)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if stored.Valid && producerTS < stored.Int64 {
			res.StoredProducerTimestamp = time.UnixMilli(stored.Int64).UTC()
			return nil, nil
		}

		// Not an upsert: on an AUTOINCREMENT table it uses up an id even when
		// it only updates.
		now := time.Now().UnixMilli()
		if errors.Is(err, sql.ErrNoRows) {
			res.Inserted = true
			err = tx.QueryRowContext(ctx, `
				INSERT INTO hosts (certname, facts_environment, facts_at, facts_producer_ts, last_seen)
				VALUES (?1, ?2, ?3, ?4, ?3)
				RETURNING id`,
				f.Certname, f.Environment, now, producerTS).Scan(&hostID)
		} else {
			_, err = tx.ExecContext(ctx, `
				UPDATE hosts SET facts_environment = ?2, facts_at = ?3, facts_producer_ts = ?4, last_seen = ?3
				WHERE id = ?1`,
				hostID, f.Environment, now, producerTS)
		}
		if err != nil {
			return nil, err
		}
		_, reactivated, err := activate(ctx, tx, s.holders, hostID, f.Certname, deactivated, expired, producerTS)
		if err != nil {
			return nil, err
		}

		old, err := storedLeaves(ctx, tx, f.Certname)
		if err != nil {
			return nil, err
		}
		st := txStmts{tx: tx}
		for path := range old {
			if _, keep := f.Leaves[path]; keep {
				continue
			}
			if _, err := st.exec(ctx, `DELETE FROM facts WHERE certname = ? AND path = ?`, f.Certname, path); err != nil {
				return nil, err
			}
		}
		for path, value := range f.Leaves {
			if prev, ok := old[path]; ok && prev == value {
				continue
			}
			if _, err := st.exec(ctx, `
				INSERT INTO facts (certname, path, value) VALUES (?, ?, ?)
				ON CONFLICT (certname, path) DO UPDATE SET value = excluded.value`,
				f.Certname, path, value); err != nil {
				return nil, err
			}
		}
		res.Applied = true
		if !reactivated || after == nil {
			return nil, nil
		}
		delta, err := hostExports(ctx, tx, f.Certname)
		if err != nil {
			return nil, err
		}
		return func() { after(delta) }, nil
	})
	if err != nil {
		return CommandResult{}, err
	}
	return res, nil
}

func storedLeaves(ctx context.Context, tx *sql.Tx, certname string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT path, value FROM facts WHERE certname = ?`, certname)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	m := map[string]string{}
	for rows.Next() {
		var p, v string
		if err := rows.Scan(&p, &v); err != nil {
			return nil, err
		}
		m[p] = v
	}
	return m, rows.Err()
}

// Facts returns the host's fact tree and facts environment. found is false
// when the host has no stored facts.
func (s *Store) Facts(ctx context.Context, certname string) (values map[string]any, environment string, found bool, err error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return nil, "", false, err
	}
	defer done()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", false, err
	}
	defer func() { _ = tx.Rollback() }() // read-only transaction: nothing to undo, only to end

	var env sql.NullString
	var ts sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT facts_environment, facts_producer_ts FROM hosts WHERE certname = ?`, certname).Scan(&env, &ts)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !ts.Valid) {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, err
	}

	rows, err := tx.QueryContext(ctx, `SELECT path, value FROM facts WHERE certname = ?`, certname)
	if err != nil {
		return nil, "", false, err
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	root := map[string]any{}
	for rows.Next() {
		var p, v string
		if err := rows.Scan(&p, &v); err != nil {
			return nil, "", false, err
		}
		if err := insertLeaf(root, p, v); err != nil {
			return nil, "", false, fmt.Errorf("facts for %s: %w", wire.Clip(certname), err)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, "", false, err
	}
	tree, err := finishTree(root)
	if err != nil {
		return nil, "", false, fmt.Errorf("facts for %s: %w", wire.Clip(certname), err)
	}
	return tree.(map[string]any), env.String, true, nil
}

// indexed is an array under construction: leaves arrive in no useful order,
// so elements are collected by index and checked for gaps in finishTree.
type indexed map[int]any

func decodeJSON(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// insertLeaf places the leaf at path (canonical JSON array) into root,
// creating objects for string steps and indexed arrays for numeric steps.
func insertLeaf(root map[string]any, path, value string) error {
	pv, err := decodeJSON(path)
	if err != nil {
		return fmt.Errorf("leaf path %q: %w", wire.Clip(path), err)
	}
	steps, ok := pv.([]any)
	if !ok || len(steps) == 0 {
		return fmt.Errorf("leaf path %q is not a non-empty array", wire.Clip(path))
	}
	if _, ok := steps[0].(string); !ok {
		return fmt.Errorf("leaf path %q does not start with a fact name", wire.Clip(path))
	}
	leaf, err := decodeJSON(value)
	if err != nil {
		return fmt.Errorf("leaf %s value: %w", wire.Clip(path), err)
	}

	var node any = root
	for i, step := range steps {
		last := i == len(steps)-1
		var child any
		if !last {
			if _, isIndex := steps[i+1].(json.Number); isIndex {
				child = indexed{}
			} else {
				child = map[string]any{}
			}
		} else {
			child = leaf
		}
		switch n := node.(type) {
		case map[string]any:
			key, ok := step.(string)
			if !ok {
				return fmt.Errorf("leaf path %q: index %s under an object", wire.Clip(path), wire.Clip(fmt.Sprint(step)))
			}
			if existing, ok := n[key]; ok && !last {
				child = existing
			} else if ok {
				return fmt.Errorf("leaf path %q: duplicate leaf", wire.Clip(path))
			} else {
				n[key] = child
			}
		case indexed:
			num, ok := step.(json.Number)
			if !ok {
				return fmt.Errorf("leaf path %q: key %s under an array", wire.Clip(path), wire.Clip(fmt.Sprint(step)))
			}
			idx, err := strconv.Atoi(string(num))
			if err != nil || idx < 0 {
				return fmt.Errorf("leaf path %q: bad index %s", wire.Clip(path), wire.Clip(string(num)))
			}
			if existing, ok := n[idx]; ok && !last {
				child = existing
			} else if ok {
				return fmt.Errorf("leaf path %q: duplicate leaf", wire.Clip(path))
			} else {
				n[idx] = child
			}
		default:
			return fmt.Errorf("leaf path %q passes through a leaf", wire.Clip(path))
		}
		node = child
	}
	return nil
}

// finishTree converts every indexed array to []any, refusing gaps.
func finishTree(v any) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			done, err := finishTree(child)
			if err != nil {
				return nil, err
			}
			t[k] = done
		}
		return t, nil
	case indexed:
		out := make([]any, len(t))
		for i, child := range t {
			if i >= len(t) {
				return nil, fmt.Errorf("array index %d with only %d elements", i, len(t))
			}
			done, err := finishTree(child)
			if err != nil {
				return nil, err
			}
			out[i] = done
		}
		return out, nil
	default:
		return v, nil
	}
}

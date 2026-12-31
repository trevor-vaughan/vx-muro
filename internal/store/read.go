package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// Host is one host's bookkeeping row. Environments are empty and times zero
// where the host has no facts or catalog, or is not deactivated or expired.
// LastSeen is when vx-muro last stored a command for the host.
type Host struct {
	Certname                                     string
	FactsEnvironment, CatalogEnvironment         string
	FactsAt, CatalogAt, DeactivatedAt, ExpiredAt time.Time
	LastSeen                                     time.Time
}

// Active reports whether the host is neither deactivated nor expired.
func (h Host) Active() bool { return h.DeactivatedAt.IsZero() && h.ExpiredAt.IsZero() }

const hostColumns = `certname, facts_environment, catalog_environment, facts_at, catalog_at, deactivated_at, expired_at, last_seen`

func scanHost(sc interface{ Scan(...any) error }) (Host, error) {
	var h Host
	var factsEnv, catalogEnv sql.NullString
	var times [4]sql.NullInt64
	var lastSeen int64
	if err := sc.Scan(&h.Certname, &factsEnv, &catalogEnv, &times[0], &times[1], &times[2], &times[3], &lastSeen); err != nil {
		return Host{}, err
	}
	h.FactsEnvironment, h.CatalogEnvironment = factsEnv.String, catalogEnv.String
	h.LastSeen = time.UnixMilli(lastSeen).UTC()
	for i, dst := range []*time.Time{&h.FactsAt, &h.CatalogAt, &h.DeactivatedAt, &h.ExpiredAt} {
		if times[i].Valid {
			*dst = time.UnixMilli(times[i].Int64).UTC()
		}
	}
	return h, nil
}

// readConn takes a read-pool connection, then readGate shared, in that
// order: a read waiting for a connection (max_read_connections are busy)
// must not hold the gate, or checkpointWAL, which closes it on the writer
// goroutine, waits for every queued read to get a connection and run, and
// the writer with it. done gives both back; the read must be over by then
// (its rows closed).
func (s *Store) readConn(ctx context.Context) (conn *sql.Conn, done func(), err error) {
	conn, err = s.read.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	s.readGate.RLock()
	return conn, func() {
		s.readGate.RUnlock()
		// Close hands the connection back to the pool; it fails only for
		// a connection already handed back.
		_ = conn.Close()
	}, nil
}

// Host returns certname's row in any state; found is false for a host
// vx-muro has never stored (or has purged).
func (s *Store) Host(ctx context.Context, certname string) (h Host, found bool, err error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return Host{}, false, err
	}
	defer done()
	h, err = scanHost(conn.QueryRowContext(ctx, `SELECT `+hostColumns+` FROM hosts WHERE certname = ?`, certname))
	if errors.Is(err, sql.ErrNoRows) {
		return Host{}, false, nil
	}
	if err != nil {
		return Host{}, false, err
	}
	return h, true, nil
}

// ActiveHosts returns every host that is neither deactivated nor expired,
// sorted by certname.
func (s *Store) ActiveHosts(ctx context.Context) ([]Host, error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := conn.QueryContext(ctx, `SELECT `+hostColumns+` FROM hosts
		WHERE deactivated_at IS NULL AND expired_at IS NULL ORDER BY certname`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	var out []Host
	for rows.Next() {
		h, err := scanHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// FactValues returns the value of the top-level fact name for every active
// host that has it, keyed by certname.
func (s *Store) FactValues(ctx context.Context, name string) (map[string]any, error) {
	return s.factValuesAt(ctx, []any{name})
}

// factValuesAt returns the value at path (object keys as strings, array
// indices as ints, path[0] the fact name) for every active host that has
// one, keyed by certname.
func (s *Store) factValuesAt(ctx context.Context, path []any) (map[string]any, error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	// Leaf paths are canonical JSON arrays, so for path ["a","b"] the value
	// itself is at ["a","b"] and its descendants are exactly the paths in
	// [`["a","b",`, `["a","b"-`).
	whole, err := wire.Canonical(path)
	if err != nil {
		return nil, err
	}
	stem := string(whole[:len(whole)-1])
	rows, err := conn.QueryContext(ctx, factValuesQuery, string(whole), stem+",", stem+"-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	roots := map[string]map[string]any{}
	for rows.Next() {
		var certname, p, v string
		if err := rows.Scan(&certname, &p, &v); err != nil {
			return nil, err
		}
		root := roots[certname]
		if root == nil {
			root = map[string]any{}
			roots[certname] = root
		}
		if err := insertLeaf(root, p, v); err != nil {
			return nil, fmt.Errorf("facts for %s: %w", wire.Clip(certname), err)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]any, len(roots))
	for certname, root := range roots {
		// Descend before finishing: only leaves at or below path were read, so
		// an array on the way down holds just the element at path and would
		// fail finishTree's gap check.
		sub, err := descend(root, path)
		if err != nil {
			return nil, fmt.Errorf("facts for %s: %w", wire.Clip(certname), err)
		}
		v, err := finishTree(sub)
		if err != nil {
			return nil, fmt.Errorf("facts for %s: %w", wire.Clip(certname), err)
		}
		out[certname] = v
	}
	return out, nil
}

// factValuesQuery takes ?1 the path's canonical JSON, ?2 and ?3 its stem
// (?1 without the closing bracket) followed by "," and "-". It walks hosts
// in rowid order and seeks each one's facts by primary key; CROSS JOIN
// fixes that order, without which SQLite scans facts. The seek is the range
// [?2, ?1], which holds ?1 and the descendants [?2, ?3). Only a stem ending
// in an array index has other paths there, e.g. ["a",10] for ["a",1], so the
// last condition drops them.
const factValuesQuery = `
	SELECT h.certname, f.path, f.value FROM hosts h CROSS JOIN facts f ON f.certname = h.certname
	WHERE f.path >= ?2 AND f.path <= ?1 AND (f.path = ?1 OR f.path < ?3)
	  AND h.deactivated_at IS NULL AND h.expired_at IS NULL`

// descend follows path from an unfinished fact tree (see insertLeaf) that
// holds a leaf at or below it.
func descend(tree any, path []any) (any, error) {
	for _, step := range path {
		switch step := step.(type) {
		case string:
			m, ok := tree.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("fact path step %q is not an object key here", step)
			}
			tree = m[step]
		case int:
			a, ok := tree.(indexed)
			if !ok {
				return nil, fmt.Errorf("fact path step %d is not an array index here", step)
			}
			if tree, ok = a[step]; !ok {
				return nil, fmt.Errorf("fact path step %d is not an array index here", step)
			}
		default:
			return nil, fmt.Errorf("fact path step %v is neither a string nor an int", step)
		}
	}
	return tree, nil
}

// ActiveCertnames returns up to limit active hosts' certnames that sort after
// after, in order.
func (s *Store) ActiveCertnames(ctx context.Context, after string, limit int) ([]string, error) {
	return s.readStrings(ctx, `SELECT certname FROM hosts
		WHERE deactivated_at IS NULL AND expired_at IS NULL AND certname > ?
		ORDER BY certname LIMIT ?`, after, limit)
}

// The inactive lists walk the certname index from the cursor, like
// ActiveCertnames, and test each row's state: the hosts table is small enough
// to need no index on it.
const (
	deactivatedCertnamesQuery = `SELECT certname FROM hosts
		WHERE deactivated_at IS NOT NULL AND certname > ?
		ORDER BY certname LIMIT ?`
	expiredCertnamesQuery = `SELECT certname FROM hosts
		WHERE deactivated_at IS NULL AND expired_at IS NOT NULL AND certname > ?
		ORDER BY certname LIMIT ?`
)

// InactiveCertnames returns up to limit certnames that sort after after, in
// order, of the deactivated hosts or, with expired, of the expired ones. A
// host that is both counts as deactivated, as in Counts.
func (s *Store) InactiveCertnames(ctx context.Context, expired bool, after string, limit int) ([]string, error) {
	query := deactivatedCertnamesQuery
	if expired {
		query = expiredCertnamesQuery
	}
	return s.readStrings(ctx, query, after, limit)
}

// HostsByFact returns up to limit active hosts' certnames that sort after
// after and whose fact at path (as for factValuesAt) is value, compared as
// canonical JSON. A scalar or empty value is one leaf seek per active host
// from after on; a non-empty object or array rebuilds every active host's
// value at path.
func (s *Store) HostsByFact(ctx context.Context, path []any, value any, after string, limit int) ([]string, error) {
	want, err := wire.Canonical(value)
	if err != nil {
		return nil, err
	}
	if isLeaf(value) {
		p, err := wire.Canonical(path)
		if err != nil {
			return nil, err
		}
		return s.readStrings(ctx, hostsByFactLeafQuery, string(p), string(want), after, limit)
	}
	values, err := s.factValuesAt(ctx, path)
	if err != nil {
		return nil, err
	}
	var out []string
	for certname, v := range values {
		if certname <= after {
			continue
		}
		got, err := wire.Canonical(v)
		if err != nil {
			return nil, fmt.Errorf("facts for %s: %w", wire.Clip(certname), err)
		}
		if string(got) == string(want) {
			out = append(out, certname)
		}
	}
	slices.Sort(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// hostsByFactLeafQuery takes ?1 the leaf's path, ?2 its value, ?3 after and
// ?4 limit. Like factValuesQuery it seeks each active host's leaf in
// certname order, so a page needs no sort.
const hostsByFactLeafQuery = `
	SELECT h.certname FROM hosts h CROSS JOIN facts f ON f.certname = h.certname AND f.path = ?1
	WHERE f.value = ?2 AND h.certname > ?3
	  AND h.deactivated_at IS NULL AND h.expired_at IS NULL
	ORDER BY h.certname LIMIT ?4`

// isLeaf reports whether v is stored as one fact leaf: a scalar, or an empty
// object or array.
func isLeaf(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	}
	return true
}

// readStrings runs a query returning one text column on the read pool.
func (s *Store) readStrings(ctx context.Context, query string, args ...any) ([]string, error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return scanStrings(rows)
}

// scanStrings reads rows of one text column and closes rows.
func scanStrings(rows *sql.Rows) ([]string, error) {
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// hostTitlesQuery selects the titles of host ?1's resources of type ?2,
// sorted.
const hostTitlesQuery = `SELECT r.title FROM hosts h CROSS JOIN host_resources hr CROSS JOIN refs r
	WHERE h.certname = ? AND hr.host_id = h.id AND r.id = hr.ref_id AND r.type = ? ORDER BY r.title`

// HostTitles returns the titles of certname's stored resources of type
// typ, sorted.
func (s *Store) HostTitles(ctx context.Context, certname, typ string) ([]string, error) {
	return s.readStrings(ctx, hostTitlesQuery, certname, typ)
}

// Holders returns, for each of titles, the certnames of the hosts (in any
// state) that store (typ, title) as a resource row, sorted; titles no host
// stores are absent. It queries inListChunk distinct titles at a time, since a
// tag bucket across hosts can hold more exports than one statement may bind,
// each chunk a read of its own, so a checkpoint can run between them. The
// holders come from the holders index, and ErrHoldersUnavailable while it
// is unusable.
func (s *Store) Holders(ctx context.Context, typ string, titles []string) (map[string][]string, error) {
	out := map[string][]string{}
	titles = slices.Compact(slices.Sorted(slices.Values(titles)))
	for chunk := range slices.Chunk(titles, inListChunk) {
		args := make([]any, 0, len(chunk)+1)
		args = append(args, typ)
		for _, t := range chunk {
			args = append(args, t)
		}
		if err := s.holdersQuery(ctx, args, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// holdersBodiesQuery selects the bodies of type ?1 and n titles, ?2 on,
// with their titles, seeking refs by (type, title) and each ref's bodies
// in bodies_by_ref.
func holdersBodiesQuery(n int) string {
	return `SELECT r.title, b.id FROM refs r CROSS JOIN bodies b
		WHERE r.type = ? AND r.title IN (` + strings.TrimSuffix(strings.Repeat("?, ", n), ", ") + `) AND b.ref_id = r.id`
}

// holdersQuery runs one Holders query; args are the type, then the titles.
// It reads the titles' bodies, then each body's holders from the index.
func (s *Store) holdersQuery(ctx context.Context, args []any, out map[string][]string) error {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return err
	}
	defer done()
	bodies := map[string][]int64{}
	err = queryEach(ctx, conn, holdersBodiesQuery(len(args)-1), args, func(rows *sql.Rows) error {
		var title string
		var body int64
		if err := rows.Scan(&title, &body); err != nil {
			return err
		}
		bodies[title] = append(bodies[title], body)
		return nil
	})
	if err != nil {
		return err
	}
	for title, ids := range bodies {
		var certnames []string
		for _, b := range ids {
			cs, err := s.holders.certnames(b)
			if err != nil {
				return err
			}
			certnames = append(certnames, cs...)
		}
		if len(certnames) > 0 {
			// A host holds one body of a ref, but one that moved to a new
			// body between two of the lookups is in both lists.
			slices.Sort(certnames)
			out[title] = slices.Compact(certnames)
		}
	}
	return nil
}

// queryEach runs query on q (a connection or transaction) and calls row for
// each row, stopping at the first error, and closes the rows.
func queryEach(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query string, args []any, row func(*sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	for rows.Next() {
		if err := row(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ResourceKey names one resource of one host. SortKey, set by Resources,
// is the key it sorts by in its list (ResourceFilter.SortKeyLen strings).
type ResourceKey struct {
	Certname string
	wire.Ref
	SortKey []string
}

// ResourceFilter selects resources for Resources. Empty fields do not
// filter. An empty Certname means every active host; a named host is
// searched whatever its state. Tag is membership in the resource's tags.
type ResourceFilter struct {
	Certname, Type, Title, Tag string
}

// ErrBadSortKey is returned (wrapped) by Resources for an after that is not a
// sort key of f's list: the wrong number of strings, or, for a tag search
// across hosts, a first string that is not a hex body digest, or a type and
// title that are not those of the body the digest names.
var ErrBadSortKey = errors.New("not a sort key of this resource list")

// sortColumns is the order Resources returns f's matches in: the columns
// that vary among them. Across hosts the refs or body_tags index each read
// walks gives the leading columns, so a page seeks to its start.
func (f ResourceFilter) sortColumns() []string {
	switch {
	case f.Certname != "" && f.Type != "":
		return []string{"r.title"}
	case f.Certname != "":
		return []string{"r.type", "r.title"}
	case f.Tag != "":
		return []string{"bt.digest", "h.certname", "r.type", "r.title"}
	case f.Type != "" && f.Title != "":
		return []string{"h.certname"}
	case f.Type != "":
		return []string{"r.title", "h.certname"}
	}
	return []string{"r.type", "r.title", "h.certname"}
}

// SortKeyLen is how many strings a sort key for f has.
func (f ResourceFilter) SortKeyLen() int { return len(f.sortColumns()) }

// sortKey is the sort key of the row (digest, certname, ref) in f's list;
// digest is the body digest as hex.
func (f ResourceFilter) sortKey(digest, certname string, ref wire.Ref) []string {
	cols := f.sortColumns()
	out := make([]string, len(cols))
	for i, c := range cols {
		switch c {
		case "bt.digest":
			out[i] = digest
		case "h.certname":
			out[i] = certname
		case "r.type":
			out[i] = ref.Type
		case "r.title":
			out[i] = ref.Title
		}
	}
	return out
}

// resourcesQuery builds Resources' query for a named host's rows, which
// selects the sort key columns and then (certname, type, title), at most
// limit rows after after (a sort key of f's list). The rows are read by
// the host_resources primary key and sorted by (type, title), with a tag
// checked per row against body_tags: a host has a catalog's worth of rows.
// CROSS JOIN fixes the join order so SQLite keeps it.
func resourcesQuery(f ResourceFilter, after []string, limit int) (string, []any) {
	cols := f.sortColumns()
	where := []string{`h.certname = ?`, `hr.host_id = h.id`, `r.id = hr.ref_id`}
	args := []any{f.Certname}
	if f.Tag != "" {
		where = append(where, `EXISTS (SELECT 1 FROM bodies b CROSS JOIN body_tags bt WHERE b.id = hr.body_id AND bt.digest = b.digest AND bt.tag = ?)`)
		args = append(args, f.Tag)
	}
	if f.Type != "" {
		where = append(where, `r.type = ?`)
		args = append(args, f.Type)
	}
	if f.Title != "" {
		where = append(where, `r.title = ?`)
		args = append(args, f.Title)
	}
	where = append(where, `(`+strings.Join(cols, ", ")+`) > (`+strings.TrimSuffix(strings.Repeat("?, ", len(cols)), ", ")+`)`)
	for _, k := range after {
		args = append(args, k)
	}
	query := `SELECT ` + strings.Join(cols, ", ") + `, h.certname, r.type, r.title
		FROM hosts h CROSS JOIN host_resources hr CROSS JOIN refs r
		WHERE ` + strings.Join(where, ` AND `) + ` ORDER BY ` + strings.Join(cols, ", ") + ` LIMIT ?`
	return query, append(args, limit)
}

// refsWalkQuery selects, for a list across hosts by type and title, by type
// or with no filter, each ref from the page start on in (type, title) order
// with its bodies' ids: refs' UNIQUE (type, title) index seeks the start
// and gives the order, and bodies_by_ref each ref's bodies. after is a sort
// key of f's list; its last string, the certname, does not narrow the refs.
func refsWalkQuery(f ResourceFilter, after []string) (string, []any) {
	cols := f.sortColumns()
	where := []string{`b.ref_id = r.id`}
	var args []any
	if f.Type != "" {
		where = append(where, `r.type = ?`)
		args = append(args, f.Type)
	}
	if f.Title != "" {
		where = append(where, `r.title = ?`)
		args = append(args, f.Title)
	}
	order := ""
	if n := len(cols) - 1; n > 0 {
		where = append(where, `(`+strings.Join(cols[:n], ", ")+`) >= (`+strings.TrimSuffix(strings.Repeat("?, ", n), ", ")+`)`)
		for _, k := range after[:n] {
			args = append(args, k)
		}
		order = ` ORDER BY ` + strings.Join(cols[:n], ", ")
	}
	return `SELECT r.type, r.title, b.id FROM refs r CROSS JOIN bodies b WHERE ` + strings.Join(where, ` AND `) + order, args
}

// tagWalkQuery selects, for a tag search across hosts, each body with the
// tag from digest on, in digest order, with its id and ref: body_tags_by_tag
// (or, with a type, body_tags_by_tag_type) seeks the start and gives the
// order, then bodies and refs are seeks by key.
func tagWalkQuery(f ResourceFilter, digest []byte) (string, []any) {
	where := []string{`bt.tag = ?`}
	args := []any{f.Tag}
	if f.Type != "" {
		where = append(where, `bt.type = ?`)
		args = append(args, f.Type)
	}
	where = append(where, `bt.digest >= ?`, `b.digest = bt.digest`, `r.id = b.ref_id`)
	args = append(args, digest)
	if f.Title != "" {
		where = append(where, `r.title = ?`)
		args = append(args, f.Title)
	}
	return `SELECT bt.digest, b.id, r.type, r.title FROM body_tags bt CROSS JOIN bodies b CROSS JOIN refs r
		WHERE ` + strings.Join(where, ` AND `) + ` ORDER BY bt.digest`, args
}

// Resources returns up to limit resources matching f that sort after after
// (nil for the first page); the next page starts after the last one's
// SortKey. The order is f's sort columns:
// (type, title) or title within a host; (type, title, certname), (title,
// certname) or certname across hosts; and for a tag search across hosts,
// body digest then (certname, type, title): stable, but not meaningful to
// people. Across hosts the hosts come from the holders index, and the error
// is ErrHoldersUnavailable while it is unusable.
func (s *Store) Resources(ctx context.Context, f ResourceFilter, after []string, limit int) ([]ResourceKey, error) {
	n := f.SortKeyLen()
	if after != nil && len(after) != n {
		return nil, fmt.Errorf("%w: it has %d strings, want %d", ErrBadSortKey, len(after), n)
	}
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	switch {
	case f.Certname != "":
		return hostResources(ctx, conn, f, after, limit)
	case f.Tag != "":
		return s.tagAcrossHosts(ctx, conn, f, after, limit)
	default:
		return s.refsAcrossHosts(ctx, conn, f, after, limit)
	}
}

// hostResources reads Resources' rows for a named host, at most limit.
func hostResources(ctx context.Context, conn *sql.Conn, f ResourceFilter, after []string, limit int) ([]ResourceKey, error) {
	if after == nil {
		after = make([]string, f.SortKeyLen())
	}
	query, args := resourcesQuery(f, after, limit)
	var keys []ResourceKey
	err := queryEach(ctx, conn, query, args, func(rows *sql.Rows) error {
		k := ResourceKey{SortKey: make([]string, f.SortKeyLen())}
		dst := make([]any, 0, len(k.SortKey)+3)
		for i := range k.SortKey {
			dst = append(dst, &k.SortKey[i])
		}
		if err := rows.Scan(append(dst, &k.Certname, &k.Type, &k.Title)...); err != nil {
			return err
		}
		keys = append(keys, k)
		return nil
	})
	return keys, err
}

// activeHolders is the active holders of bodies after afterCertname ("" for
// all), in certname order, at most n of them. The bodies are one ref's, and
// a host holds one body of a ref. It holds the index's read lock for one
// body at a time, so a host that moves to a new body in between can be found
// under both; it is returned once.
func (s *Store) activeHolders(bodies []int64, afterCertname string, n int) ([]string, error) {
	var out []string
	for _, b := range bodies {
		taken := 0
		err := s.holders.each(b, afterCertname, true, func(c string) bool {
			out = append(out, c)
			taken++
			return taken < n
		})
		if err != nil {
			return nil, err
		}
	}
	if len(bodies) > 1 {
		slices.Sort(out)
		out = slices.Compact(out)
	}
	return out[:min(len(out), n)], nil
}

// refsAcrossHosts reads up to want of Resources' rows across hosts for a
// type and title, a type or no filter: refs in (type, title) order from the
// page start (refsWalkQuery), each ref's rows its bodies' active holders in
// certname order. It stops reading refs once the page is full.
func (s *Store) refsAcrossHosts(ctx context.Context, conn *sql.Conn, f ResourceFilter, after []string, want int) ([]ResourceKey, error) {
	cursor := after
	if cursor == nil {
		cursor = make([]string, f.SortKeyLen())
	}
	query, args := refsWalkQuery(f, cursor)
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	var keys []ResourceKey
	var ref wire.Ref
	var bodies []int64
	// flush adds ref's rows: on the cursor's own ref, those after the
	// cursor's certname, its last string.
	flush := func() error {
		afterCertname := ""
		if n := len(cursor) - 1; after != nil && slices.Equal(f.sortKey("", "", ref)[:n], after[:n]) {
			afterCertname = after[n]
		}
		certnames, err := s.activeHolders(bodies, afterCertname, want-len(keys))
		for _, c := range certnames {
			keys = append(keys, ResourceKey{Certname: c, Ref: ref, SortKey: f.sortKey("", c, ref)})
		}
		return err
	}
	for rows.Next() {
		var r wire.Ref
		var body int64
		if err := rows.Scan(&r.Type, &r.Title, &body); err != nil {
			return nil, err
		}
		if len(bodies) > 0 && r != ref {
			if err := flush(); err != nil {
				return nil, err
			}
			if len(keys) >= want {
				return keys, nil
			}
			bodies = bodies[:0]
		}
		ref = r
		bodies = append(bodies, body)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(bodies) > 0 {
		if err := flush(); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// tagAcrossHosts reads up to want of Resources' rows for a tag search across
// hosts: bodies with the tag in digest order from the cursor's digest
// (tagWalkQuery), each body's rows its active holders in certname order. A
// cursor's type and title are its body's (the digest fixes the ref), so the
// rest of the cursor's body is its holders after the cursor's certname; a
// cursor naming a stored body under another type or title is ErrBadSortKey,
// and a body that has lost every holder since adds nothing. It stops reading
// bodies once the page is full.
func (s *Store) tagAcrossHosts(ctx context.Context, conn *sql.Conn, f ResourceFilter, after []string, want int) ([]ResourceKey, error) {
	// The first page starts at the empty digest, below every stored one.
	from := []byte{}
	if after != nil && after[0] != "" {
		var err error
		if from, err = digestBytes(after[0]); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrBadSortKey, err)
		}
	}
	query, args := tagWalkQuery(f, from)
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	var keys []ResourceKey
	for len(keys) < want && rows.Next() {
		var digest []byte
		var body int64
		var ref wire.Ref
		if err := rows.Scan(&digest, &body, &ref.Type, &ref.Title); err != nil {
			return nil, err
		}
		hexDigest := hex.EncodeToString(digest)
		afterCertname := ""
		if after != nil && bytes.Equal(digest, from) {
			if got := (wire.Ref{Type: after[2], Title: after[3]}); got != ref {
				return nil, fmt.Errorf("%w: the cursor's body is %s, not %s", ErrBadSortKey, wire.Clip(ref.String()), wire.Clip(got.String()))
			}
			afterCertname = after[1]
		}
		certnames, err := s.activeHolders([]int64{body}, afterCertname, want-len(keys))
		if err != nil {
			return nil, err
		}
		for _, c := range certnames {
			keys = append(keys, ResourceKey{Certname: c, Ref: ref, SortKey: f.sortKey(hexDigest, c, ref)})
		}
	}
	return keys, rows.Err()
}

// edgeSelect names an edge's ends through refs; e is the edges row.
const edgeSelect = `SELECT src.type, src.title, dst.type, dst.title, e.relationship`

// resourceEdgesQuery selects host ?1's edges with ref ?2 as source or target.
// The relationship is a code, so Resource sorts them by its name.
const resourceEdgesQuery = edgeSelect + `
	FROM edges e CROSS JOIN refs src CROSS JOIN refs dst
	WHERE e.host_id = ?1 AND e.source_id = ?2 AND src.id = e.source_id AND dst.id = e.target_id
	UNION
	` + edgeSelect + `
	FROM edges e CROSS JOIN refs src CROSS JOIN refs dst
	WHERE e.host_id = ?1 AND e.target_id = ?2 AND src.id = e.source_id AND dst.id = e.target_id`

// hostEdgesQuery selects every edge of the host named ?, in no particular
// order: its caller, the walk, builds a map from them, so it is not sorted.
const hostEdgesQuery = edgeSelect + `
	FROM hosts h CROSS JOIN edges e CROSS JOIN refs src CROSS JOIN refs dst
	WHERE h.certname = ? AND e.host_id = h.id AND src.id = e.source_id AND dst.id = e.target_id`

// resourceRowQuery selects host ?1's resource (?2, ?3): the host's and the
// ref's ids, and the body.
const resourceRowQuery = `SELECT h.id, r.id, b.body
	FROM hosts h CROSS JOIN refs r CROSS JOIN host_resources hr CROSS JOIN bodies b
	WHERE h.certname = ? AND r.type = ? AND r.title = ? AND hr.host_id = h.id AND hr.ref_id = r.id AND b.id = hr.body_id`

// Resource returns certname's resource ref and the edges that have it as
// source or target, sorted, read in one transaction. found is false when the
// host does not have the resource.
func (s *Store) Resource(ctx context.Context, certname string, ref wire.Ref) (r wire.Resource, edges []wire.Edge, found bool, err error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return wire.Resource{}, nil, false, err
	}
	defer done()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return wire.Resource{}, nil, false, err
	}
	defer func() { _ = tx.Rollback() }() // read-only transaction: nothing to undo, only to end
	var body string
	var hostID, refID int64
	err = tx.QueryRowContext(ctx, resourceRowQuery, certname, ref.Type, ref.Title).Scan(&hostID, &refID, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return wire.Resource{}, nil, false, nil
	}
	if err != nil {
		return wire.Resource{}, nil, false, err
	}
	if r, err = wire.DecodeResourceBody([]byte(body)); err != nil {
		return wire.Resource{}, nil, false, fmt.Errorf("stored body of %s on %s: %w", wire.Clip(ref.String()), wire.Clip(certname), err)
	}
	rows, err := tx.QueryContext(ctx, resourceEdgesQuery, hostID, refID)
	if err != nil {
		return wire.Resource{}, nil, false, err
	}
	if edges, err = scanEdges(rows); err != nil {
		return wire.Resource{}, nil, false, err
	}
	sort.Slice(edges, func(i, j int) bool { return wire.EdgeLess(edges[i], edges[j]) })
	return r, edges, true, nil
}

// Edges returns every edge of certname's catalog, in no particular order.
func (s *Store) Edges(ctx context.Context, certname string) ([]wire.Edge, error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := conn.QueryContext(ctx, hostEdgesQuery, certname)
	if err != nil {
		return nil, err
	}
	return scanEdges(rows)
}

// scanEdges reads edgeSelect rows and closes rows.
func scanEdges(rows *sql.Rows) ([]wire.Edge, error) {
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	var out []wire.Edge
	var code int64
	for rows.Next() {
		out = append(out, wire.Edge{}) // scanned in place: a local would be heap-allocated per row
		e := &out[len(out)-1]
		if err := rows.Scan(&e.Source.Type, &e.Source.Title, &e.Target.Type, &e.Target.Title, &code); err != nil {
			return nil, err
		}
		var err error
		if e.Relationship, err = relName(code); err != nil {
			return nil, err
		}
	}
	return out, rows.Err()
}

// HostExports returns certname's exported resources, sorted by (type, title);
// none when the host is deactivated or expired, as its exports are then not
// collectable.
func (s *Store) HostExports(ctx context.Context, certname string) ([]wire.Resource, error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := conn.QueryContext(ctx, hostExportsQuery, certname)
	if err != nil {
		return nil, err
	}
	m, err := scanExports(rows)
	if err != nil {
		return nil, err
	}
	return m[certname].Upserts, nil
}

// Counts is the number of hosts in each state and of stored resources.
type Counts struct {
	// A host that is both deactivated and expired counts as Deactivated.
	Active, Deactivated, Expired int
	// Resources counts every host's stored resources, inactive hosts' included.
	Resources int
}

// Counts returns the current host counts, read from hosts, and the resource
// count, kept in memory (ResourceCount).
func (s *Store) Counts(ctx context.Context) (Counts, error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return Counts{}, err
	}
	defer done()
	var c Counts
	err = conn.QueryRowContext(ctx, `SELECT
		  count(*) FILTER (WHERE deactivated_at IS NULL AND expired_at IS NULL),
		  count(*) FILTER (WHERE deactivated_at IS NOT NULL),
		  count(*) FILTER (WHERE deactivated_at IS NULL AND expired_at IS NOT NULL)
		FROM hosts`).Scan(&c.Active, &c.Deactivated, &c.Expired)
	c.Resources = int(s.ResourceCount())
	return c, err
}

// ResourceCount returns the number of stored resources across all hosts as
// of the last commit, without touching the database.
func (s *Store) ResourceCount() int64 { return s.resources.Load() }

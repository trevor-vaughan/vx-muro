package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// ExportDelta is how one write changed a host's exported resources, for the
// export index: Upserts are exported resources to add or replace, Deletes are
// references no longer exported.
type ExportDelta struct {
	Certname    string
	Environment string
	Upserts     []wire.Resource
	Deletes     []wire.Ref
}

// CatalogResult describes what ReplaceCatalog did. Applied is false only for a
// catalog older than the stored one. Unchanged means the content digest
// matched, so only the check-in was recorded. Added, Removed and Changed are
// the host_resources rows added, removed and changed, sorted by (type,
// title): a collected copy elided now but stored before counts as removed.
//
// Exports is empty while the host stays deactivated or expired. When this
// catalog reactivated the host it holds every exported resource, because the
// index dropped them all on deactivation or expiry.
type CatalogResult struct {
	CommandResult
	Unchanged               bool
	Added, Removed, Changed []wire.Ref
	Exports                 ExportDelta
}

// preparedResource is a resource with its body encoded before the write job.
// digest is the body digest's 32 bytes, as stored. The resource itself
// (res) is kept only when exported, for the export index; the rest of the
// write needs only its body, tags and exported flag, and a catalog waiting
// in the command queue (command_ack queued) holds every resource this way:
// its decoded parameters took several times the memory of its bodies.
type preparedResource struct {
	exported bool
	tags     []string
	res      wire.Resource // zero unless exported
	body     []byte
	digest   []byte
}

// catalogDigests remembers the catalog_digest each host's last applied
// catalog committed, so PrepareCatalog can tell, without a query, that a
// catalog equals the stored one. It is a hint, never an authority:
// ApplyCatalog compares under the write transaction, so a missing or stale
// entry costs only the work the hint would have saved. It is filled as
// catalogs commit (a host's first catalog after a restart is prepared in
// full) and emptied of a host when Purge deletes it. The zero value is
// ready to use.
type catalogDigests struct {
	mu sync.RWMutex
	m  map[string][]byte
}

func (d *catalogDigests) get(certname string) []byte {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.m[certname]
}

func (d *catalogDigests) set(certname string, digest []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.m == nil {
		d.m = map[string][]byte{}
	}
	d.m[certname] = digest
}

func (d *catalogDigests) forget(certnames []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, certname := range certnames {
		delete(d.m, certname)
	}
}

// storedResource is a host_resources row with its body's digest and
// exported flag.
type storedResource struct {
	refID    int64
	bodyID   int64
	digest   []byte
	exported bool
}

// ReplaceCatalog stores c as the host's resources and edges, except the
// collected copies its staged collections stand for (planElision): those,
// and their edges, are not stored; the records that stand for them are. A
// catalog whose ContentDigest and elision match the stored ones only
// updates the host row (and its collection records). Otherwise
// the host's stored rows are compared with c by (type, title) and only the
// differences are written, in one transaction. A catalog whose
// producer_timestamp is older than the stored catalog's is not applied. after
// (if non-nil) runs post-commit on the writer goroutine when the catalog was
// applied.
//
// collections are the collection queries the host made while compiling c. When
// the catalog is applied they replace the host's stored collection rows in the
// same transaction, even for an unchanged catalog. nil and empty both mean the
// host collected nothing, so its rows are cleared. An unapplied (older)
// catalog leaves the stored rows alone.
//
// ReplaceCatalog is PrepareCatalog then ApplyCatalog: a convenience for
// specs. Production calls the two itself.
func (s *Store) ReplaceCatalog(ctx context.Context, deadline time.Time, c wire.Catalog, collections []CollectionRecord, after func(CatalogResult)) (CatalogResult, error) {
	p, err := s.PrepareCatalog(c, collections)
	if err != nil {
		return CatalogResult{}, err
	}
	return s.ApplyCatalog(ctx, deadline, p, after)
}

// PreparedCatalog is a catalog and its collection records with everything
// ReplaceCatalog does that needs no store done: digests, the elision plan,
// the bodies to store. Build it with PrepareCatalog.
//
// The bodies to store (want) and the edges (wantEdges) are built, unless the
// catalog was prepared as equal to the one stored (pending is set): then
// they are left unbuilt, and c keeps the resources and edges to store, so that
// ApplyCatalog can still build them if the stored catalog is no longer the
// one it was equal to, or the host needs its exports restored.
type PreparedCatalog struct {
	c             wire.Catalog
	collections   []CollectionRecord
	want          map[wire.Ref]preparedResource
	wantEdges     map[wire.Edge]bool
	pending       *pendingBuild
	contentDigest []byte
	size          int64 // bytes of the bodies to store
}

// pendingBuild is what buildRows needs besides the catalog, whose Resources
// and Edges are then only the ones to store.
type pendingBuild struct {
	sums [][32]byte // body digest of c.Resources[i]
}

// PrepareCatalog does the work of ReplaceCatalog(c, collections) that needs
// no write, on the caller's goroutine, so the writer only applies it
// (ApplyCatalog). It refuses a catalog the store cannot hold. When the
// catalog's stored digest equals the one s last committed for its host, it
// leaves the rows to store unbuilt (the writer records only the check-in for
// it, and most catalogs of a fleet are unchanged), which saves encoding and
// copying every body.
//
// The digest s remembers is a hint, read without the writer: another catalog
// for the host may commit, or the host be purged, before this one is
// applied. ApplyCatalog compares under the write transaction and builds the
// rows itself when the hint was stale, so the result is the one a catalog
// prepared with its rows built gives.
func (s *Store) PrepareCatalog(c wire.Catalog, collections []CollectionRecord) (PreparedCatalog, error) {
	return prepareCatalog(c, collections, s.digests.get(c.Certname))
}

// prepareCatalog is PrepareCatalog; stored, if non-nil, is the catalog_digest
// the host is believed to hold. With nil it always builds the rows to store.
func prepareCatalog(c wire.Catalog, collections []CollectionRecord, stored []byte) (PreparedCatalog, error) {
	// Digest every resource through one buffer, decide what to elide, then
	// keep the bodies of the resources that will be stored: at all-collect-
	// all scale most of a catalog is elided copies whose bodies are never
	// written.
	sums := make([][32]byte, len(c.Resources))
	sizes := make([]int, len(c.Resources))
	refs := make(map[wire.Ref]bool, len(c.Resources))
	var buf bytes.Buffer
	for i, r := range c.Resources {
		sums[i] = r.BodySum(&buf)
		sizes[i] = buf.Len()
		refs[r.Ref()] = true
	}
	// wire's decoder already refuses such edges; the store checks again
	// because the ref sweep relies on every stored edge joining two
	// resources of its host's catalog.
	for _, e := range c.Edges {
		for _, ref := range []wire.Ref{e.Source, e.Target} {
			if !refs[ref] {
				return PreparedCatalog{}, fmt.Errorf("catalog for %s: edge %s %s %s refers to absent resource %s",
					wire.Clip(c.Certname), wire.Clip(e.Source.String()), e.Relationship, wire.Clip(e.Target.String()), wire.Clip(ref.String()))
			}
		}
	}
	plan := planElision(c, sums, collections)
	var size int64
	for i, r := range c.Resources {
		if !plan.elided[r.Ref()] {
			size += int64(sizes[i])
		}
	}
	contentDigest, err := digestBytes(c.ContentDigest())
	if err != nil {
		return PreparedCatalog{}, fmt.Errorf("catalog for %s: %w", wire.Clip(c.Certname), err)
	}
	p := PreparedCatalog{c: c, collections: plan.records, size: size,
		contentDigest: storedCatalogDigest(contentDigest, plan)}
	if stored != nil && bytes.Equal(stored, p.contentDigest) {
		// Keep only what buildRows would encode: the stored resources and
		// the edges joining two of them. The elided copies, most of a
		// catalog at all-collect-all scale, are not retained while the
		// catalog waits in the command queue.
		kept := make([]wire.Resource, 0, len(c.Resources)-len(plan.elided))
		keptSums := make([][32]byte, 0, cap(kept))
		for i, r := range c.Resources {
			if !plan.elided[r.Ref()] {
				kept = append(kept, r)
				keptSums = append(keptSums, sums[i])
			}
		}
		keptEdges := make([]wire.Edge, 0, len(c.Edges))
		for _, e := range c.Edges {
			if !plan.elided[e.Source] && !plan.elided[e.Target] {
				keptEdges = append(keptEdges, e)
			}
		}
		p.c.Resources, p.c.Edges = kept, keptEdges
		p.pending = &pendingBuild{sums: keptSums}
		return p, nil
	}
	p.want, p.wantEdges = buildRows(c, sums, plan.elided)
	// The write needs the catalog's metadata only: its resources and edges
	// are in want and wantEdges.
	p.c.Resources, p.c.Edges = nil, nil
	return p, nil
}

// buildRows encodes the bodies to store and the edges that join two stored
// resources: everything of c that plan.elided does not stand for. sums[i] is
// the body digest of c.Resources[i].
func buildRows(c wire.Catalog, sums [][32]byte, elided map[wire.Ref]bool) (map[wire.Ref]preparedResource, map[wire.Edge]bool) {
	var buf bytes.Buffer
	want := make(map[wire.Ref]preparedResource, len(c.Resources)-len(elided))
	for i, r := range c.Resources {
		if elided[r.Ref()] {
			continue
		}
		buf.Reset()
		r.WriteBody(&buf)
		p := preparedResource{exported: r.Exported, tags: r.Tags, body: bytes.Clone(buf.Bytes()), digest: sums[i][:]}
		if r.Exported {
			p.res = r
		}
		want[r.Ref()] = p
	}
	wantEdges := make(map[wire.Edge]bool, len(c.Edges))
	for _, e := range c.Edges {
		if !elided[e.Source] && !elided[e.Target] {
			wantEdges[e] = true
		}
	}
	return want, wantEdges
}

// earlyBodiesBatch is how many new bodies one transaction of
// storeBodiesEarly stores, and the most a catalog may have and not
// have them stored early. 10,000 hold the writer for well under a
// second, about as long as the last transaction of a 50,000-resource catalog
// does; smaller batches would not shorten the longest wait by much, and
// write more, since each rewrites pages the others did (measured:
// docs/maintainer/performance.md). A variable so tests can lower it.
var earlyBodiesBatch = 10_000

// storeBodiesEarly stores the bodies of want that are new to the store
// ahead of the catalog's own transaction, earlyBodiesBatch to a
// transaction, when there are more than that. A monitoring host's first
// collection of every host's checks brings tens of thousands of new bodies,
// seconds of writing; in batches, writes already queued or submitted
// meanwhile go in between, and the catalog's transaction has only the host's
// rows left to write. Under command_ack queued the commands spooled behind
// the catalog still wait for all of it: they are submitted in order, each
// once the one before is queued, and the catalog is queued last.
//
// No host holds a body stored early until that transaction commits, so a
// read of the host sees the old catalog or the new, and nothing depends on
// such a body: which bodies are new is read without the writer, and the body
// sweep may delete them again before the catalog is applied. ApplyCatalog
// stores whatever is missing. If the catalog is never applied, the sweep removes them; if it is
// sent again first, it finds them stored. A catalog prepared as equal to the
// stored one that no longer is (PreparedCatalog.pending) has no rows built
// yet and is stored in one transaction.
func (s *Store) storeBodiesEarly(ctx context.Context, deadline time.Time, want map[wire.Ref]preparedResource) error {
	if len(want) <= earlyBodiesBatch {
		return nil
	}
	fresh, err := s.newBodies(ctx, deadline, want)
	if err != nil {
		return err
	}
	if len(fresh) <= earlyBodiesBatch {
		return nil
	}
	// In digest order each batch writes neighbouring pages of the indexes
	// keyed by digest, not pages all over them that the next writes again.
	slices.SortFunc(fresh, func(a, b wire.Ref) int { return bytes.Compare(want[a].digest, want[b].digest) })
	// The command is queued (OnQueued) when its catalog is, not its bodies.
	ctx = OnQueued(ctx, nil)
	for batch := range slices.Chunk(fresh, earlyBodiesBatch) {
		var size int64
		for _, ref := range batch {
			size += int64(len(want[ref].body))
		}
		err := s.submitCommand(ctx, deadline, size, func(ctx context.Context, tx *sql.Tx) (func(), error) {
			st := txStmts{tx: tx}
			for _, ref := range batch {
				refID, err := refIDFor(ctx, &st, ref, s.known)
				if err != nil {
					return nil, err
				}
				if _, err := bodyIDFor(ctx, &st, ref, refID, want[ref], s.known); err != nil {
					return nil, err
				}
			}
			return nil, nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// newBodies returns the resources of want whose bodies the store does not
// hold, as a reader sees it. It reports a failure as a write job does. Each
// inListChunk of them is a read of its own, so a checkpoint can run between
// them.
func (s *Store) newBodies(ctx context.Context, deadline time.Time, want map[wire.Ref]preparedResource) ([]wire.Ref, error) {
	readCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var fresh []wire.Ref
	for chunk := range slices.Chunk(slices.Collect(maps.Keys(want)), inListChunk) {
		args := make([]any, len(chunk))
		for i, ref := range chunk {
			args[i] = want[ref].digest
		}
		stored, err := s.storedDigests(readCtx, args)
		if err != nil {
			select {
			case <-s.quit:
				return nil, ErrClosed
			default:
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if readCtx.Err() != nil {
				return nil, ErrWriteTimeout
			}
			return nil, err
		}
		for _, ref := range chunk {
			if !stored[[32]byte(want[ref].digest)] {
				fresh = append(fresh, ref)
			}
		}
	}
	return fresh, nil
}

// storedDigests is those of digests (at most inListChunk) that name a
// stored body.
func (s *Store) storedDigests(ctx context.Context, digests []any) (map[[32]byte]bool, error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	stored := make(map[[32]byte]bool, len(digests))
	err = queryEach(ctx, conn, `SELECT digest FROM bodies WHERE digest IN (?`+strings.Repeat(`,?`, len(digests)-1)+`)`, digests,
		func(rows *sql.Rows) error {
			var digest []byte
			if err := rows.Scan(&digest); err != nil {
				return err
			}
			stored[[32]byte(digest)] = true
			return nil
		})
	return stored, err
}

// ApplyCatalog stores a prepared catalog as ReplaceCatalog describes, the
// bodies of one with very many new ones ahead of it (storeBodiesEarly).
func (s *Store) ApplyCatalog(ctx context.Context, deadline time.Time, p PreparedCatalog, after func(CatalogResult)) (CatalogResult, error) {
	c, collections, want, wantEdges, contentDigest := p.c, p.collections, p.want, p.wantEdges, p.contentDigest
	producerTS := c.ProducerTimestamp.UnixMilli()
	// rows builds want and wantEdges when p left them unbuilt, once, in the
	// writer: only a catalog that turns out to differ from the stored one,
	// or that reactivates its host, needs them.
	rows := func() {
		if p.pending != nil {
			want, wantEdges = buildRows(c, p.pending.sums, nil)
			p.pending = nil
		}
	}
	if err := s.storeBodiesEarly(ctx, deadline, want); err != nil {
		return CatalogResult{}, err
	}
	var result CatalogResult
	err := s.submitCommand(ctx, deadline, p.size, func(ctx context.Context, tx *sql.Tx) (func(), error) {
		result = CatalogResult{CommandResult: commandResult(producerTS),
			Exports: ExportDelta{Certname: c.Certname, Environment: c.Environment}}
		var hostID int64
		var storedTS, deactivated, expired sql.NullInt64
		var storedDigest []byte
		err := tx.QueryRowContext(ctx, `SELECT id, catalog_producer_ts, catalog_digest, deactivated_at, expired_at FROM hosts WHERE certname = ?`,
			c.Certname).Scan(&hostID, &storedTS, &storedDigest, &deactivated, &expired)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if storedTS.Valid && producerTS < storedTS.Int64 {
			result.StoredProducerTimestamp = time.UnixMilli(storedTS.Int64).UTC()
			return nil, nil
		}

		// Not an upsert: on an AUTOINCREMENT table it uses up an id even when
		// it only updates.
		now := time.Now().UnixMilli()
		if errors.Is(err, sql.ErrNoRows) {
			result.Inserted = true
			err = tx.QueryRowContext(ctx, `
				INSERT INTO hosts (certname, catalog_environment, catalog_at, catalog_producer_ts, catalog_digest, last_seen)
				VALUES (?1, ?2, ?3, ?4, ?5, ?3)
				RETURNING id`,
				c.Certname, c.Environment, now, producerTS, contentDigest).Scan(&hostID)
		} else {
			_, err = tx.ExecContext(ctx, `
				UPDATE hosts SET catalog_environment = ?2, catalog_at = ?3, catalog_producer_ts = ?4, catalog_digest = ?5, last_seen = ?3
				WHERE id = ?1`,
				hostID, c.Environment, now, producerTS, contentDigest)
		}
		if err != nil {
			return nil, err
		}
		active, reactivated, err := activate(ctx, tx, s.holders, hostID, c.Certname, deactivated, expired, producerTS)
		if err != nil {
			return nil, err
		}
		result.Applied = true
		if err := replaceCollections(ctx, tx, c.Certname, collections); err != nil {
			return nil, err
		}

		if storedDigest != nil && bytes.Equal(storedDigest, contentDigest) {
			result.Unchanged = true
		} else {
			rows()
			stored, err := storedResources(ctx, tx, hostID)
			if err != nil {
				return nil, err
			}
			if err := writeResources(ctx, tx, hostID, stored, want, &result, s.known, s.holders); err != nil {
				return nil, err
			}
			if err := writeEdges(ctx, tx, hostID, wantEdges, s.known); err != nil {
				return nil, err
			}
			if err := moveResourceCount(ctx, tx, int64(len(result.Added)-len(result.Removed))); err != nil {
				return nil, err
			}
			if active && !reactivated {
				result.Exports.Upserts, result.Exports.Deletes = exportChanges(stored, want)
			}
		}
		if reactivated {
			rows()
			for _, p := range want {
				if p.exported {
					result.Exports.Upserts = append(result.Exports.Upserts, p.res)
				}
			}
			sort.Slice(result.Exports.Upserts, func(i, j int) bool {
				return wire.RefLess(result.Exports.Upserts[i].Ref(), result.Exports.Upserts[j].Ref())
			})
		}
		// after hands r to the export index; ReplaceCatalog returns result.
		// Neither may see the other change its slices. The resources in
		// them still share their Parameters and Tags with c and with each
		// other: both sides treat those as read-only.
		r := result
		r.Added, r.Removed, r.Changed = slices.Clone(r.Added), slices.Clone(r.Removed), slices.Clone(r.Changed)
		r.Exports.Upserts, r.Exports.Deletes = slices.Clone(r.Exports.Upserts), slices.Clone(r.Exports.Deletes)
		return func() {
			s.resources.Add(int64(len(r.Added) - len(r.Removed)))
			s.digests.set(c.Certname, contentDigest)
			if after != nil {
				after(r)
			}
		}, nil
	})
	if err != nil {
		return CatalogResult{}, err
	}
	return result, nil
}

// moveResourceCount adds delta to the resource_count kept in meta (see
// resourceCount), in the transaction that added or removed the rows.
func moveResourceCount(ctx context.Context, tx *sql.Tx, delta int64) error {
	if delta == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE meta SET value = CAST(value AS INTEGER) + ? WHERE key = 'resource_count'`, delta)
	return err
}

func storedResources(ctx context.Context, tx *sql.Tx, hostID int64) (map[wire.Ref]storedResource, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT r.type, r.title, hr.ref_id, hr.body_id, b.digest, b.exported
		FROM host_resources hr CROSS JOIN refs r CROSS JOIN bodies b
		WHERE hr.host_id = ? AND r.id = hr.ref_id AND b.id = hr.body_id`, hostID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	m := map[wire.Ref]storedResource{}
	for rows.Next() {
		var ref wire.Ref
		var sr storedResource
		if err := rows.Scan(&ref.Type, &ref.Title, &sr.refID, &sr.bodyID, &sr.digest, &sr.exported); err != nil {
			return nil, err
		}
		m[ref] = sr
	}
	return m, rows.Err()
}

// txStmts prepares each statement once per transaction, on first use, so a
// catalog write of thousands of rows parses its handful of statements once
// rather than once per row. Statements close with the transaction.
type txStmts struct {
	tx    *sql.Tx
	stmts map[string]*sql.Stmt
}

func (t *txStmts) prepared(ctx context.Context, query string) (*sql.Stmt, error) {
	stmt, ok := t.stmts[query]
	if !ok {
		var err error
		if stmt, err = t.tx.PrepareContext(ctx, query); err != nil {
			return nil, err
		}
		if t.stmts == nil {
			t.stmts = map[string]*sql.Stmt{}
		}
		t.stmts[query] = stmt
	}
	return stmt, nil
}

func (t *txStmts) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	stmt, err := t.prepared(ctx, query)
	if err != nil {
		return nil, err
	}
	return stmt.ExecContext(ctx, args...)
}

// scanRow runs a query expected to return one row and scans it into dest;
// the error is sql.ErrNoRows when there is none.
func (t *txStmts) scanRow(ctx context.Context, query string, args []any, dest ...any) error {
	stmt, err := t.prepared(ctx, query)
	if err != nil {
		return err
	}
	return stmt.QueryRowContext(ctx, args...).Scan(dest...)
}

// writeResources brings the host's host_resources rows from stored to want,
// inserting the bodies and refs it newly references (unless known has them),
// stages each row it adds or removes in h, and records the refs it added,
// removed and changed in result.
func writeResources(ctx context.Context, tx *sql.Tx, hostID int64, stored map[wire.Ref]storedResource, want map[wire.Ref]preparedResource, result *CatalogResult, known *knownRows, h *holders) error {
	st := txStmts{tx: tx}
	for ref, old := range stored {
		if _, keep := want[ref]; keep {
			continue
		}
		if _, err := st.exec(ctx, `DELETE FROM host_resources WHERE host_id = ? AND ref_id = ?`, hostID, old.refID); err != nil {
			return err
		}
		h.remove(old.bodyID, hostID)
		result.Removed = append(result.Removed, ref)
	}
	for ref, p := range want {
		old, had := stored[ref]
		if had && bytes.Equal(old.digest, p.digest) {
			continue
		}
		refID := old.refID
		if !had {
			var err error
			if refID, err = refIDFor(ctx, &st, ref, known); err != nil {
				return err
			}
		}
		bodyID, err := bodyIDFor(ctx, &st, ref, refID, p, known)
		if err != nil {
			return err
		}
		if had {
			if _, err := st.exec(ctx, `UPDATE host_resources SET body_id = ? WHERE host_id = ? AND ref_id = ?`,
				bodyID, hostID, refID); err != nil {
				return err
			}
			h.remove(old.bodyID, hostID)
			h.add(bodyID, hostID)
			result.Changed = append(result.Changed, ref)
			continue
		}
		if _, err := st.exec(ctx, `INSERT INTO host_resources (host_id, ref_id, body_id) VALUES (?, ?, ?)`,
			hostID, refID, bodyID); err != nil {
			return err
		}
		h.add(bodyID, hostID)
		result.Added = append(result.Added, ref)
	}
	sortRefs(result.Added)
	sortRefs(result.Removed)
	sortRefs(result.Changed)
	return nil
}

// bodyIDFor returns the id of p's body, storing it (writeBody) unless known
// has it.
func bodyIDFor(ctx context.Context, st *txStmts, ref wire.Ref, refID int64, p preparedResource, known *knownRows) (int64, error) {
	if id, ok := known.bodyID(p.digest); ok {
		return id, nil
	}
	id, err := writeBody(ctx, st, ref, refID, p)
	if err != nil {
		return 0, err
	}
	known.sawBody(p.digest, id)
	return id, nil
}

// writeBody stores p's body, as ref's (whose refs id is refID), and its tags
// unless the body is stored already, and returns the body's id.
func writeBody(ctx context.Context, st *txStmts, ref wire.Ref, refID int64, p preparedResource) (int64, error) {
	ins, err := st.exec(ctx, `INSERT OR IGNORE INTO bodies (digest, ref_id, exported, body) VALUES (?, ?, ?, ?)`,
		p.digest, refID, p.exported, string(p.body))
	if err != nil {
		return 0, err
	}
	n, err := ins.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n == 0 {
		// A body already stored already has its tags.
		var id int64
		err := st.scanRow(ctx, `SELECT id FROM bodies WHERE digest = ?`, []any{p.digest}, &id)
		return id, err
	}
	id, err := ins.LastInsertId()
	if err != nil {
		return 0, err
	}
	for _, tag := range p.tags {
		if _, err := st.exec(ctx, `INSERT OR IGNORE INTO body_tags (digest, tag, type) VALUES (?, ?, ?)`, p.digest, tag, ref.Type); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// relationships maps each edge relationship code, fixed by schema 6, to its
// name: the closed set wire's catalog decoder accepts.
var relationships = [...]string{1: "contains", 2: "before", 3: "required-by", 4: "notifies", 5: "subscription-of"}

// relCode is the edges.relationship code of rel.
func relCode(rel string) (int64, error) {
	for code, name := range relationships {
		if code > 0 && name == rel {
			return int64(code), nil
		}
	}
	return 0, fmt.Errorf("edge relationship %q has no stored code", rel)
}

// relName is the relationship an edges.relationship code stands for.
func relName(code int64) (string, error) {
	if code < 1 || code >= int64(len(relationships)) {
		return "", fmt.Errorf("stored edge relationship code %d is not one of 1-%d", code, len(relationships)-1)
	}
	return relationships[code], nil
}

// refIDFor is ref's refs id, adding the row when there is none; known saves
// looking up the ids of refs the writer has seen.
func refIDFor(ctx context.Context, st *txStmts, ref wire.Ref, known *knownRows) (int64, error) {
	if id, ok := known.refID(ref); ok {
		return id, nil
	}
	var id int64
	err := st.scanRow(ctx, `SELECT id FROM refs WHERE type = ? AND title = ?`, []any{ref.Type, ref.Title}, &id)
	if errors.Is(err, sql.ErrNoRows) {
		err = st.scanRow(ctx, `INSERT INTO refs (type, title) VALUES (?, ?) RETURNING id`, []any{ref.Type, ref.Title}, &id)
	}
	if err != nil {
		return 0, err
	}
	known.sawRef(ref, id)
	return id, nil
}

// edgeKey is an edges row's key after the host: its ends as refs ids and
// its relationship code.
type edgeKey struct {
	source, target, relationship int64
}

// writeEdges brings the host's edges rows to want; known saves looking up
// the ids of refs the writer has seen.
func writeEdges(ctx context.Context, tx *sql.Tx, hostID int64, want map[wire.Edge]bool, known *knownRows) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT src.id, src.type, src.title, dst.id, dst.type, dst.title, e.relationship
		FROM edges e CROSS JOIN refs src CROSS JOIN refs dst
		WHERE e.host_id = ? AND src.id = e.source_id AND dst.id = e.target_id`, hostID)
	if err != nil {
		return err
	}
	// Rows mostly persist across a change, so want's size is the size to expect.
	stored := make(map[wire.Edge]edgeKey, len(want))
	ids := make(map[wire.Ref]int64, len(want))
	var e wire.Edge // scanned into on every row, so one heap allocation, not one per row
	var k edgeKey
	for rows.Next() {
		if err := rows.Scan(&k.source, &e.Source.Type, &e.Source.Title, &k.target, &e.Target.Type, &e.Target.Title, &k.relationship); err != nil {
			_ = rows.Close() // the error being returned is the one that matters
			return err
		}
		if e.Relationship, err = relName(k.relationship); err != nil {
			_ = rows.Close() // the error being returned is the one that matters
			return err
		}
		stored[e] = k
		ids[e.Source], ids[e.Target] = k.source, k.target
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close() // the error being returned is the one that matters
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	st := txStmts{tx: tx}
	for e, k := range stored {
		if want[e] {
			continue
		}
		if _, err := st.exec(ctx, `DELETE FROM edges WHERE host_id = ? AND source_id = ? AND target_id = ? AND relationship = ?`,
			hostID, k.source, k.target, k.relationship); err != nil {
			return err
		}
	}
	refID := func(ref wire.Ref) (int64, error) {
		if id, ok := ids[ref]; ok {
			return id, nil
		}
		id, err := refIDFor(ctx, &st, ref, known)
		if err != nil {
			return 0, err
		}
		ids[ref] = id
		return id, nil
	}
	for e := range want {
		if _, ok := stored[e]; ok {
			continue
		}
		rel, err := relCode(e.Relationship)
		if err != nil {
			return err
		}
		source, err := refID(e.Source)
		if err != nil {
			return err
		}
		target, err := refID(e.Target)
		if err != nil {
			return err
		}
		if _, err := st.exec(ctx, `INSERT INTO edges (host_id, source_id, target_id, relationship) VALUES (?, ?, ?, ?)`,
			hostID, source, target, rel); err != nil {
			return err
		}
	}
	return nil
}

// exportChanges is the export delta from stored to want for a host that stays
// active: exported resources that are new, changed or newly exported are
// upserts; exported resources that are gone or no longer exported are deletes.
func exportChanges(stored map[wire.Ref]storedResource, want map[wire.Ref]preparedResource) (upserts []wire.Resource, deletes []wire.Ref) {
	for ref, old := range stored {
		if !old.exported {
			continue
		}
		if p, ok := want[ref]; !ok || !p.exported {
			deletes = append(deletes, ref)
		}
	}
	for ref, p := range want {
		if !p.exported {
			continue
		}
		if old, ok := stored[ref]; ok && bytes.Equal(old.digest, p.digest) {
			continue
		}
		upserts = append(upserts, p.res)
	}
	sortRefs(deletes)
	sort.Slice(upserts, func(i, j int) bool { return wire.RefLess(upserts[i].Ref(), upserts[j].Ref()) })
	return upserts, deletes
}

func sortRefs(refs []wire.Ref) {
	sort.Slice(refs, func(i, j int) bool { return wire.RefLess(refs[i], refs[j]) })
}

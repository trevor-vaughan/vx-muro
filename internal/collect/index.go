package collect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"iter"
	"maps"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// Row is one collected resource, its body digest (wire.Resource.BodyDigest),
// the body digest of the copy a collecting catalog holds
// (wire.Resource.Collected), and the host (and that host's catalog
// environment) that exported it.
type Row struct {
	Certname, Environment, Digest, CollectedDigest string
	Resource                                       wire.Resource
	// JSON is the row as /pdb/query/v4/resources sends it (encodeRow),
	// trailing newline included. Shared by every snapshot holding the
	// entry: never modify it.
	JSON []byte
	// matchedBytes is what the row takes of a record's matched set encoded
	// for the spool: the JSON of [type, title, collected digest] and a comma.
	matchedBytes int
}

// entry is a Row with the canonical JSON of each parameter value and of its
// digest key, computed once on write, as Row.JSON is, so neither Collect nor
// the response encodes.
type entry struct {
	Row
	params map[string]string
	// key is the canonical JSON of [certname, type, title, body digest], one
	// element of the array Collect's digest covers.
	key []byte
}

// block is one host's exports of one type, sorted by title. Never mutated
// after publication, so snapshots share every block a write does not touch.
// A block owns its rows array: no other block points into it, so replacing a
// block frees its rows once no snapshot holds it.
type block struct {
	certname string
	rows     []entry
	// tagSet is rows' tags, for pruning collections.
	tagSet
}

// host is the writer's record of one host's current exports.
type host struct {
	env     string
	entries map[wire.Ref]entry
}

// Index is the in-memory export index. Readers (Collect) load an immutable
// snapshot through an atomic pointer and never block each other or the
// writer. Writes (Apply, RemoveHost, Load) are serialised: Apply and
// RemoveHost come from the store writer's after hooks, Load runs at startup.
// Each Apply or RemoveHost publishes a new snapshot that copies the type map
// and, for each touched type, the chunk slice, the one or two chunks it
// changes (setBlock) and the one host's block it replaces, inserts or removes.
type Index struct {
	// snap maps type to its chunks, whose blocks, concatenated, are sorted
	// by certname; no block is empty and no type has no chunk. Never
	// mutated after publication.
	snap atomic.Pointer[map[string][]*chunk]

	mu    sync.Mutex
	hosts map[string]*host
	// encoded is the sum of len(Row.JSON) over hosts' entries, written
	// under mu.
	encoded atomic.Int64
}

// NewIndex returns an empty index.
func NewIndex() *Index {
	x := &Index{hosts: map[string]*host{}}
	x.snap.Store(&map[string][]*chunk{})
	return x
}

// Load replaces the whole index with m, one delta per host whose Upserts are
// all of that host's exports (store.Exports). It must complete before the
// store writer accepts commands, or deltas applied meanwhile would be lost.
func (x *Index) Load(m map[string]store.ExportDelta) {
	hosts := make(map[string]*host, len(m))
	all := map[string][]entry{}
	var encoded int64
	for certname, d := range m {
		h := &host{env: d.Environment, entries: make(map[wire.Ref]entry, len(d.Upserts))}
		for _, r := range d.Upserts {
			h.entries[r.Ref()] = newEntry(certname, h.env, r)
		}
		hosts[certname] = h
		for _, e := range h.entries {
			encoded += int64(len(e.JSON))
			all[e.Resource.Type] = append(all[e.Resource.Type], e)
		}
	}
	next := make(map[string][]*chunk, len(all))
	for typ, rows := range all {
		sort.Slice(rows, func(i, j int) bool { return entryLess(rows[i], rows[j]) })
		var blocks []*block
		for lo := 0; lo < len(rows); {
			hi := lo + 1
			for hi < len(rows) && rows[hi].Certname == rows[lo].Certname {
				hi++
			}
			mine := slices.Clone(rows[lo:hi])
			blocks = append(blocks, &block{certname: rows[lo].Certname, rows: mine, tagSet: rowsTagSet(mine)})
			lo = hi
		}
		next[typ] = chunksOf(blocks)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.hosts = hosts
	x.encoded.Store(encoded)
	x.snap.Store(&next)
}

// Apply records one write's change to a host's exports: Deletes are removed,
// then Upserts are added or replace the resource with the same (type, title).
// d.Environment becomes the host's environment even when there is nothing to
// upsert or delete, for a host the index knows; for one it does not, a
// delta with nothing to upsert changes nothing (it has no exports to
// delete) and adds no entry.
func (x *Index) Apply(d store.ExportDelta) {
	// Build the entries before taking the lock, which they do not need.
	upserts := make([]entry, len(d.Upserts))
	for i, r := range d.Upserts {
		upserts[i] = newEntry(d.Certname, d.Environment, r)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	h := x.hosts[d.Certname]
	if h == nil {
		if len(upserts) == 0 {
			return
		}
		h = &host{env: d.Environment, entries: map[wire.Ref]entry{}}
		x.hosts[d.Certname] = h
	}
	// Re-encode kept entries for a new environment.
	var moved map[wire.Ref]entry
	if h.env != d.Environment {
		moved = make(map[wire.Ref]entry, len(h.entries))
		for ref, e := range h.entries {
			moved[ref] = e.withEnv(d.Environment)
		}
	}
	encoded := x.encoded.Load()
	touched := map[string]bool{}
	if moved != nil {
		h.env = d.Environment
		for ref, m := range moved {
			encoded += int64(len(m.JSON) - len(h.entries[ref].JSON))
			h.entries[ref] = m
			touched[ref.Type] = true
		}
	}
	for _, ref := range d.Deletes {
		if e, ok := h.entries[ref]; ok {
			encoded -= int64(len(e.JSON))
			delete(h.entries, ref)
			touched[ref.Type] = true
		}
	}
	for _, e := range upserts {
		ref := e.Resource.Ref()
		encoded += int64(len(e.JSON) - len(h.entries[ref].JSON))
		h.entries[ref] = e
		touched[e.Resource.Type] = true
	}
	x.encoded.Store(encoded)
	x.publish(d.Certname, hostEntries(h, touched), touched)
}

// RemoveHost drops every export of certname (deactivation, expiry, purge).
func (x *Index) RemoveHost(certname string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	h := x.hosts[certname]
	if h == nil {
		return
	}
	delete(x.hosts, certname)
	touched := map[string]bool{}
	encoded := x.encoded.Load()
	for ref, e := range h.entries {
		encoded -= int64(len(e.JSON))
		touched[ref.Type] = true
	}
	x.encoded.Store(encoded)
	x.publish(certname, nil, touched)
}

// EncodedBytes returns the bytes of the encoded rows (Row.JSON) of the
// current exports. Superseded entries a staged View still pins are not
// counted.
func (x *Index) EncodedBytes() int64 {
	return x.encoded.Load()
}

// hostEntries returns h's entries of each touched type, sorted by title.
func hostEntries(h *host, touched map[string]bool) map[string][]entry {
	mine := make(map[string][]entry, len(touched))
	for ref, e := range h.entries {
		if touched[ref.Type] {
			mine[ref.Type] = append(mine[ref.Type], e)
		}
	}
	for _, es := range mine {
		sort.Slice(es, func(i, j int) bool { return es[i].Resource.Title < es[j].Resource.Title })
	}
	return mine
}

// publish replaces certname's block of each touched type with one holding
// mine's rows (no block for a type absent from mine) and stores the new
// snapshot. Callers hold x.mu.
func (x *Index) publish(certname string, mine map[string][]entry, touched map[string]bool) {
	if len(touched) == 0 {
		return
	}
	old := *x.snap.Load()
	next := maps.Clone(old)
	for typ := range touched {
		var b *block
		if rows := mine[typ]; len(rows) > 0 {
			b = &block{certname: certname, rows: rows, tagSet: rowsTagSet(rows)}
		}
		if chunks := setBlock(old[typ], certname, b); chunks != nil {
			next[typ] = chunks
		} else {
			delete(next, typ)
		}
	}
	x.snap.Store(&next)
}

// View is the exports of one type as the index held them at one moment.
// It is immutable and costs one slice header to keep. What it pins is the
// chunk slice it was taken from and, of that type, the chunks and blocks
// writes have replaced since: per publish, the chunk slice it copied, the
// one or two chunks it changed and the block it superseded.
type View struct{ chunks []*chunk }

// View returns the current exports of type typ.
func (x *Index) View(typ string) View {
	return View{chunks: (*x.snap.Load())[typ]}
}

// Collect returns the exports matching q, sorted by (certname, type, title),
// without q.ExcludeHost's. digest covers every match including
// q.ExcludeHost's, so it is the same for every collector of one query. The
// returned resources share maps and slices with the index; callers must not
// modify them. q.Type must be the type v was taken for. A large filter over
// many rows takes seconds, so the evaluation stops once ctx ends, returning
// its error and nothing else.
//
// The digest is what wire.Digest gives for the array of every match's
// [certname, type, title, body digest], hashed from the keys newEntry
// canonicalised, so it cannot fail here.
func (v View) Collect(ctx context.Context, q Query) (rows []Row, digest string, err error) {
	if q.Filter == nil {
		if n := v.rowCount(q.ExcludeHost); n > 0 {
			rows = make([]Row, 0, n)
		}
	}
	h := sha256.New()
	h.Write([]byte{'['})
	matched := false
	if err := v.each(ctx, q, func(e *entry) {
		if matched {
			h.Write([]byte{','})
		}
		matched = true
		h.Write(e.key)
		if e.Certname != q.ExcludeHost {
			rows = append(rows, e.Row)
		}
	}); err != nil {
		return nil, "", err
	}
	h.Write([]byte{']'})
	return rows, hex.EncodeToString(h.Sum(nil)), nil
}

// Each calls f with every export Collect would return, in its order, without
// copying rows or computing the digest. The rows are the index's own; callers
// must not modify them. It returns ctx's error once ctx has ended, after
// which f may have seen only some of the matches.
func (v View) Each(ctx context.Context, q Query, f func(*Row)) error {
	return v.each(ctx, q, func(e *entry) {
		if e.Certname != q.ExcludeHost {
			f(&e.Row)
		}
	})
}

// All yields every export of v in Collect's order, sorted by (certname,
// title), without copying rows or computing a digest. The rows are the
// index's own; callers must not modify them.
func (v View) All() iter.Seq[*Row] {
	return func(yield func(*Row) bool) {
		for _, c := range v.chunks {
			for _, b := range c.blocks {
				for i := range b.rows {
					if !yield(&b.rows[i].Row) {
						return
					}
				}
			}
		}
	}
}

// rowCount is the number of v's rows not exported by excluded: exactly what an
// unfiltered Collect returns, from the blocks' lengths without visiting rows.
func (v View) rowCount(excluded string) int {
	n := 0
	for _, c := range v.chunks {
		for _, b := range c.blocks {
			if b.certname != excluded {
				n += len(b.rows)
			}
		}
	}
	return n
}

// ctxCheckRows is how many rows of one block View.each evaluates between
// checks of its context. One host's block can hold thousands of rows.
const ctxCheckRows = 64

// each calls f with every entry of v matching q.Filter, in Collect's order.
// It skips a chunk, then a block, whose tag set q.Filter cannot match
// (Expr.mayMatch): those hold no matching row, so the entries and order are
// those of a full scan. It checks ctx before each chunk and block, skipped or
// not, and every ctxCheckRows rows within a block, and returns its error once
// it has ended.
func (v View) each(ctx context.Context, q Query, f func(e *entry)) error {
	for _, c := range v.chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if q.Filter != nil && !q.Filter.mayMatch(c.tagSet) {
			continue
		}
		for _, b := range c.blocks {
			if err := ctx.Err(); err != nil {
				return err
			}
			if q.Filter != nil && !q.Filter.mayMatch(b.tagSet) {
				continue
			}
			for i := range b.rows {
				if i > 0 && i%ctxCheckRows == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				e := &b.rows[i]
				if q.Filter != nil && !q.Filter.eval(e.Resource, e.params) {
					continue
				}
				f(e)
			}
		}
	}
	return nil
}

// Types returns the types with at least one export, sorted.
func (x *Index) Types() []string {
	return slices.Sorted(maps.Keys(*x.snap.Load()))
}

// newEntry builds the index entry of r exported by certname in environment env.
func newEntry(certname, env string, r wire.Resource) entry {
	params := make(map[string]string, r.Parameters.Len())
	for name, c := range r.Parameters.All() {
		params[name] = string(c)
	}
	digest := r.BodyDigest()
	// Canonical cannot fail for a []string.
	key, _ := wire.Canonical([]string{certname, r.Type, r.Title, digest})
	collected := r.Collected().BodyDigest()
	matched, _ := json.Marshal([3]string{r.Type, r.Title, collected}) // nor can Marshal
	return entry{Row: Row{Certname: certname, Environment: env, Digest: digest, CollectedDigest: collected, Resource: r, JSON: encodeRow(certname, env, digest, r),
		matchedBytes: len(matched) + 1},
		params: params, key: key}
}

// withEnv returns a copy of e in environment env with its row re-encoded,
// sharing e's canonical parameters, digests and key (none depends on the
// environment).
func (e entry) withEnv(env string) entry {
	e.Environment, e.JSON = env, encodeRow(e.Certname, env, e.Digest, e.Resource)
	return e
}

func entryLess(a, b entry) bool {
	if a.Certname != b.Certname {
		return a.Certname < b.Certname
	}
	return a.Resource.Title < b.Resource.Title
}

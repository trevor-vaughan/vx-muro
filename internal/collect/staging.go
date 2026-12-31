package collect

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

type stagingKey struct{ certname, typ, filter string }

// staged is one staged collection: its record, its query and the view of
// the index it was answered from. Take rebuilds the matched set from them,
// so what a record keeps (size) does not grow with what its query matched (a
// failing compile leaves it staged for collection_staging_timeout), and
// the view pins only the chunks and blocks of its type that writes
// replaced since (View). The view never changes, so neither does the number
// of rows matched, or their encoded size.
type staged struct {
	rec          store.CollectionRecord
	q            Query
	view         View
	rows         int
	encodedBytes int64 // sum of Row.matchedBytes
}

// Staging holds each host's collection records in memory from the moment the
// query is answered until the host's own replace catalog takes them. A compile
// that fails never sends a catalog, so its records stay here until they
// expire. All of them together take at most maxStagedBytes. Safe for
// concurrent use.
type Staging struct {
	timeout time.Duration
	now     func() time.Time
	mu      sync.Mutex
	staged  map[stagingKey]*staged
	bytes   int64 // the sum of size over staged
}

// maxStagedBytes is the most that all staged records together may take, as
// size counts them: some 40,000 with ordinary filters. A record is there for
// the time a compile takes, or for collection_staging_timeout when it fails.
const maxStagedBytes = 64 << 20

// termBytes is what one term or operator of a parsed filter takes besides its
// text. Each has a "[" of its own.
const termBytes = 48

// size is what the record of k is counted to take, which depends on nothing
// else. The text of its filter is held as such, and up to twice more parsed: a
// value and its JSON.
func (k stagingKey) size() int64 {
	return recordBytes + int64(len(k.certname)+len(k.typ)+3*len(k.filter)+termBytes*strings.Count(k.filter, "["))
}

// Staged is a host's staged records before their matched sets are built, and
// what building those takes.
type Staged struct {
	// Queries is how many records there are, and Matches how many resources
	// they matched, one matched twice counted twice.
	Queries, Matches int
	// Size bounds the memory of what Take returns.
	Size int64
	// Encoded bounds the JSON text of the same, as the spool holds it.
	Encoded int64
	// Take removes the records from the Staging and returns them, ordered by
	// (type, filter), each with its matched set
	// (store.CollectionRecord.Matched) rebuilt from the view the query was
	// answered from, so it holds exactly the rows the host was sent. One
	// taken by another, or staged anew, meanwhile is left out: Size holds
	// whenever Take is called.
	// It never returns nil: an empty result means the host collected
	// nothing, and store.ReplaceCatalog then clears the host's rows.
	Take func() []store.CollectionRecord
	// Drop removes the records as Take does, building nothing.
	Drop func()
}

// What a staged record takes besides its matched rows, and what each of
// those takes in a map that has just grown: its reference and digest are two
// strings more than twice over, the text being the index's.
const (
	recordBytes = 1 << 10
	refBytes    = 128
)

// NewStaging returns a Staging that drops records older than timeout.
func NewStaging(timeout time.Duration, now func() time.Time) *Staging {
	return &Staging{timeout: timeout, now: now, staged: map[stagingKey]*staged{}}
}

// Record stages one collection: q as the host q.ExcludeHost asked it,
// answered from view (Index.View(q.Type)) with the rows and digest that
// view.Collect(q) gave; the rows are not kept. A repeat of the same
// (certname, type, filter) replaces the earlier one, so the latest wins.
// It reports false, having staged nothing, when the unexpired records leave no
// room for this one: evicting one would change what its host's catalog stores.
func (s *Staging) Record(q Query, digest string, view View, rows []Row) bool {
	filter := FilterString(q.Filter)
	var encoded int64
	for i := range rows {
		encoded += int64(rows[i].matchedBytes)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := stagingKey{q.ExcludeHost, q.Type, filter}
	if _, ok := s.staged[k]; ok {
		s.drop(k) // the new one fits in its place, being of the same size
	}
	size := k.size()
	if s.bytes+size > maxStagedBytes {
		s.dropExpired()
		if s.bytes+size > maxStagedBytes {
			return false
		}
	}
	s.bytes += size
	s.staged[k] = &staged{
		rec:  store.CollectionRecord{Certname: q.ExcludeHost, Type: q.Type, Filter: filter, Digest: digest, At: s.now()},
		q:    q,
		view: view,
		rows: len(rows), encodedBytes: encoded,
	}
	return true
}

// drop removes the record of k, which must be staged, and gives back what it
// counted for; s.mu is held.
func (s *Staging) drop(k stagingKey) {
	delete(s.staged, k)
	s.bytes -= k.size()
}

// Staged returns certname's unexpired records, which stay staged until its
// Take is called.
func (s *Staging) Staged(certname string) Staged {
	s.mu.Lock()
	defer s.mu.Unlock()
	mine := map[stagingKey]*staged{}
	var out Staged
	cutoff := s.now().Add(-s.timeout)
	for k, st := range s.staged {
		if k.certname != certname || st.rec.At.Before(cutoff) {
			continue
		}
		mine[k] = st
		out.Queries++
		out.Matches += st.rows
		out.Size += recordBytes + int64(len(k.filter)) + int64(st.rows)*refBytes
		// JSON takes at most six bytes for one of a string.
		out.Encoded += recordBytes + 6*int64(len(k.certname)+len(k.typ)+len(k.filter)) + st.encodedBytes
	}
	out.Drop = func() { s.remove(mine) }
	out.Take = func() []store.CollectionRecord { s.remove(mine); return build(mine) }
	return out
}

// remove removes the records in mine, and from mine those staged no longer.
func (s *Staging) remove(mine map[stagingKey]*staged) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, st := range mine {
		if s.staged[k] == st {
			s.drop(k)
		} else {
			delete(mine, k)
		}
	}
}

// build is what Staged.Take returns for the records in mine.
func build(mine map[stagingKey]*staged) []store.CollectionRecord {
	out := make([]store.CollectionRecord, 0, len(mine))
	for _, st := range mine {
		r := st.rec
		r.Matched = map[wire.Ref]string{}
		// Take serves a stored command, which the client's context must not cut
		// short; context.Background never ends, so there is no error.
		_ = st.view.each(context.Background(), st.q, func(e *entry) {
			if e.Certname == st.q.ExcludeHost {
				return
			}
			ref := e.Resource.Ref()
			if d, seen := r.Matched[ref]; seen && d != e.CollectedDigest {
				r.Matched[ref] = ""
				return
			}
			r.Matched[ref] = e.CollectedDigest
		})
		out = append(out, r)
	}
	sortRecords(out)
	return out
}

// Len returns the number of records staged, expired or not.
func (s *Staging) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.staged)
}

// Sweep drops every expired record, bounding memory for hosts that collect
// but never deliver a catalog.
func (s *Staging) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropExpired()
}

// dropExpired is Sweep with s.mu held.
func (s *Staging) dropExpired() {
	cutoff := s.now().Add(-s.timeout)
	for k, st := range s.staged {
		if st.rec.At.Before(cutoff) {
			s.drop(k)
		}
	}
}

func sortRecords(rs []store.CollectionRecord) {
	sort.Slice(rs, func(i, j int) bool {
		if rs[i].Type != rs[j].Type {
			return rs[i].Type < rs[j].Type
		}
		return rs[i].Filter < rs[j].Filter
	})
}

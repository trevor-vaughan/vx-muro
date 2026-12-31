package store

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
)

// holders is the in-memory index of which hosts hold which bodies: for each
// body id, the ids of the hosts with a host_resources row pointing at it,
// sorted by those hosts' certnames. Cross-host reads page through a body's
// holders in certname order, so a page is a binary search and a scan.
//
// It relies on certnames being unique across hosts (hosts.certname is
// UNIQUE) and immutable once set, so they are a strict total order that
// the binary searches can use. commit panics if a change breaks that, removes a
// row that is not there, or names an id below 1 or, for a host, an id that does
// not fit a uint32: the index no longer matches the database, and the caller
// recovers by rebuilding it with load. A commit that panics leaves the index
// half-applied and marked unusable, before it releases the write lock, so no
// reader sees the half-applied state: the readers return ErrHoldersUnavailable
// until a load succeeds. A purged host (dropHost) is forgotten, so its id may
// be set again with another certname.
//
// It costs 4 bytes per host_resources row (a uint32 host id), plus a map
// entry per body some host holds and one per host. Both maps are keyed by
// id and hold live entries only: body and host ids are AUTOINCREMENT, so
// they grow for as long as the store lives (every changed resource body is
// a new id), and a slice indexed by id would cost memory for every id ever
// issued. A body's entry goes when its last holder does; a host's when it
// is purged. Ids are SQLite INTEGER PRIMARY KEYs, which are positive. A body
// id is kept as an int64, so the index has no ceiling on bodies; a host id is
// a uint32 (a host takes an id only when a new certname appears), and load
// returns an error for one that does not fit.
//
// Like knownRows, changes are staged by the writer goroutine (setHost, add,
// remove, dropHost) and applied once its transaction commits (commit); begin
// drops what a transaction that did not commit left. Readers (each, count,
// certnames, unusable) may run on any goroutine. each holds the read
// lock while it calls yield, so yield must not call any holders method,
// reader or writer: a commit waiting for the lock blocks new readers, and
// the call would deadlock.
type holders struct {
	mu     sync.RWMutex
	lists  map[int64][]uint32    // by body id: holder host ids, sorted by certname; never empty
	hosts  map[uint32]holderHost // by host id
	broken bool                  // a commit panicked and no load has succeeded since
	staged stagedHolders
}

// holderHost is a host as the index knows it.
type holderHost struct {
	name   string
	active bool // neither deactivated nor expired
}

// ErrHoldersUnavailable is returned (wrapped) by the reads that need the
// holders index (Resources across hosts, Holders, Exports) and by the body
// sweep while the index is unusable: an update to it panicked and the
// rebuild from host_resources has not yet succeeded. Retrying later may
// succeed: the writer retries the rebuild at the first commit after a
// backoff of 1 s, doubling per consecutive failure up to 1 min (applyHolders).
var ErrHoldersUnavailable = errors.New("store: the holders index is being rebuilt; cross-host reads are unavailable")

// stagedHolders is what the writer's open transaction has done to the index.
type stagedHolders struct {
	hosts []stagedHost
	rows  []stagedRow
	gone  []int64 // purged hosts, forgotten after their rows are removed
}

type stagedHost struct {
	id     int64
	name   string
	active bool
}

type stagedRow struct {
	body, host int64
	remove     bool
}

func newHolders() *holders {
	return &holders{lists: map[int64][]uint32{}, hosts: map[uint32]holderHost{}}
}

// idOf is v as a host id, if v is one SQLite could have assigned and a
// uint32 holds.
func idOf(v int64) (uint32, bool) {
	if v < 1 || v > math.MaxUint32 {
		return 0, false
	}
	return uint32(v), true
}

// setHost stages a host's certname and state, for a new host or a change
// of state.
func (h *holders) setHost(id int64, certname string, active bool) {
	h.staged.hosts = append(h.staged.hosts, stagedHost{id, certname, active})
}

// add stages a host_resources row's insertion.
func (h *holders) add(body, host int64) {
	h.staged.rows = append(h.staged.rows, stagedRow{body: body, host: host})
}

// remove stages a host_resources row's deletion.
func (h *holders) remove(body, host int64) {
	h.staged.rows = append(h.staged.rows, stagedRow{body: body, host: host, remove: true})
}

// dropHost stages a purge: the host leaves every body in bodies, which are
// the bodies its rows pointed at, and is forgotten.
func (h *holders) dropHost(id int64, bodies []int64) {
	for _, b := range bodies {
		h.remove(b, id)
	}
	h.staged.gone = append(h.staged.gone, id)
}

// begin drops what the last transaction staged and did not commit.
func (h *holders) begin() {
	h.staged.hosts = h.staged.hosts[:0]
	h.staged.rows = h.staged.rows[:0]
	h.staged.gone = h.staged.gone[:0]
}

// commit applies what the transaction staged: host changes first, so the
// rows find their hosts' certnames, then the rows in order, then purges. It
// panics as the type's comment says, leaving the index unusable; applying
// changes to an unusable index leaves it unusable.
func (h *holders) commit() {
	h.mu.Lock()
	defer h.mu.Unlock()
	wasBroken := h.broken
	h.broken = true // until every change is applied
	for _, s := range h.staged.hosts {
		id := mustID("host", s.id)
		if old, ok := h.hosts[id]; ok && old.name != s.name {
			panic(fmt.Sprintf("holders: host %d changed certname from %q to %q", id, old.name, s.name))
		}
		h.hosts[id] = holderHost{s.name, s.active}
	}
	for _, r := range h.staged.rows {
		body, host := mustBodyID(r.body), mustID("host", r.host)
		if r.remove {
			h.removeHolder(body, host)
		} else {
			h.addHolder(body, host)
		}
	}
	for _, id := range h.staged.gone {
		delete(h.hosts, mustID("host", id))
	}
	h.broken = wasBroken
	h.begin()
}

// mustBodyID is v as a body id, or a panic: SQLite never assigns one below 1.
func mustBodyID(v int64) int64 {
	if v < 1 {
		panic(fmt.Sprintf("holders: body id %d does not fit the index", v))
	}
	return v
}

// mustID is v as a host id, or a panic naming what it is the id of.
func mustID(what string, v int64) uint32 {
	id, ok := idOf(v)
	if !ok {
		panic(fmt.Sprintf("holders: %s id %d does not fit the index", what, v))
	}
	return id
}

// certnameOf is the certname of host id, "" if it is not known.
func (h *holders) certnameOf(id uint32) string { return h.hosts[id].name }

// seek is where the holder with certname would be in list, and whether one
// is there.
func (h *holders) seek(list []uint32, certname string) (int, bool) {
	return slices.BinarySearchFunc(list, certname, func(id uint32, c string) int {
		return strings.Compare(h.certnameOf(id), c)
	})
}

// addHolder and removeHolder need the write lock. Adding a host that is
// already a holder changes nothing; removing a body's last holder removes
// the body's entry.
func (h *holders) addHolder(body int64, host uint32) {
	list := h.lists[body]
	pos, found := h.seek(list, h.certnameOf(host))
	switch {
	case !found:
		h.lists[body] = slices.Insert(list, pos, host)
	case list[pos] != host:
		panic(fmt.Sprintf("holders: hosts %d and %d of body %d share certname %q", host, list[pos], body, h.certnameOf(host)))
	}
}

func (h *holders) removeHolder(body int64, host uint32) {
	list := h.lists[body]
	pos, found := h.seek(list, h.certnameOf(host))
	if !found || list[pos] != host {
		panic(fmt.Sprintf("holders: host %d is not a holder of body %d", host, body))
	}
	if len(list) == 1 {
		delete(h.lists, body)
		return
	}
	h.lists[body] = slices.Delete(list, pos, pos+1)
}

// load replaces the whole index with the hosts and the (body, host) rows the
// iterators yield, for Open and for a rebuild, and makes it usable. It reads
// hosts first. On an error, from an iterator or from an id it cannot hold,
// the index is left as it was, usable or not. What was staged is discarded.
func (h *holders) load(
	hosts func(yield func(id int64, certname string, active bool) bool) error,
	rows func(yield func(body, host int64) bool) error,
) error {
	known := map[uint32]holderHost{}
	var bad error
	err := hosts(func(id int64, certname string, isActive bool) bool {
		u, ok := idOf(id)
		if !ok {
			bad = fmt.Errorf("holders: host id %d does not fit the index", id)
			return false
		}
		known[u] = holderHost{certname, isActive}
		return true
	})
	if err = errors.Join(err, bad); err != nil {
		return err
	}

	// byRank lists host ids in certname order and rank inverts it, so a body's
	// holders sort as plain integers: the host's rank.
	byRank := make([]uint32, 0, len(known))
	for id := range known {
		byRank = append(byRank, id)
	}
	slices.SortFunc(byRank, func(a, b uint32) int { return strings.Compare(known[a].name, known[b].name) })
	rank := make(map[uint32]uint32, len(byRank))
	for r, id := range byRank {
		rank[id] = uint32(r)
	}

	lists := map[int64][]uint32{}
	// Rows arrive in host order, so a row's host is nearly always the
	// previous row's: remember its rank instead of looking it up each time.
	var lastHost int64
	var lastRank uint32
	haveLast := false
	err = rows(func(body, host int64) bool {
		if body < 1 {
			bad = fmt.Errorf("holders: body id %d does not fit the index", body)
			return false
		}
		if !haveLast || host != lastHost {
			u, _ := idOf(host)
			r, ok := rank[u]
			if !ok {
				bad = fmt.Errorf("holders: row of body %d names unknown host %d", body, host)
				return false
			}
			lastHost, lastRank, haveLast = host, r, true
		}
		r := lastRank
		lists[body] = append(lists[body], r)
		return true
	})
	if err = errors.Join(err, bad); err != nil {
		return err
	}

	// Sort by rank, drop repeats and copy to a slice of exactly the size
	// needed: append left up to twice that, and the index is long-lived.
	for b, ranks := range lists {
		slices.Sort(ranks)
		ranks = slices.Compact(ranks)
		exact := make([]uint32, len(ranks))
		for i, r := range ranks {
			exact[i] = byRank[r]
		}
		lists[b] = exact
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	h.lists, h.hosts = lists, known
	h.broken = false
	h.begin()
	return nil
}

// unusable reports whether a commit panicked and no load has succeeded
// since; the readers then return ErrHoldersUnavailable.
func (h *holders) unusable() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.broken
}

// count is how many hosts hold body, in any state.
func (h *holders) count(body int64) (int, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.broken {
		return 0, ErrHoldersUnavailable
	}
	return len(h.list(body)), nil
}

// list is body's holders. Callers hold at least the read lock.
func (h *holders) list(body int64) []uint32 {
	return h.lists[body]
}

// each yields the certnames of body's holders in order, those after
// afterCertname ("" for all), until yield returns false. activeOnly skips
// hosts that are deactivated or expired. It yields nothing and returns
// ErrHoldersUnavailable while the index is unusable.
func (h *holders) each(body int64, afterCertname string, activeOnly bool, yield func(certname string) bool) error {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.broken {
		return ErrHoldersUnavailable
	}
	list := h.list(body)
	start := 0
	if afterCertname != "" {
		pos, found := h.seek(list, afterCertname)
		if found {
			pos++
		}
		start = pos
	}
	for _, id := range list[start:] {
		host := h.hosts[id]
		if activeOnly && !host.active {
			continue
		}
		if !yield(host.name) {
			return nil
		}
	}
	return nil
}

// certnames is every holder of body, in any state, in order, or
// ErrHoldersUnavailable while the index is unusable.
func (h *holders) certnames(body int64) ([]string, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.broken {
		return nil, ErrHoldersUnavailable
	}
	list := h.list(body)
	out := make([]string, 0, len(list))
	for _, id := range list {
		out = append(out, h.certnameOf(id))
	}
	return out, nil
}

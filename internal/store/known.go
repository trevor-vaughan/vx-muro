package store

import "github.com/voxpupuli/vx-muro/internal/wire"

// knownBytes caps what knownRows remembers, counted as the bytes of each
// ref's type and title and of each digest plus knownEntryBytes per entry
// for the maps' own overhead (an estimate); past it nothing more is added
// and the rows are looked up as without it. A variable so tests can lower
// it.
var knownBytes int64 = 64 << 20

const knownEntryBytes = 64

// knownRows is what the writer knows to be committed of the rows every
// catalog shares, so it need not look them up again for each host: the id
// of each refs row and of each bodies row (by digest) it has seen. At fill,
// when every catalog is new, those lookups are a quarter of a catalog's
// write.
//
// Only the writer goroutine uses it. What a transaction finds or writes is
// held apart (pending) and kept only once it commits (commit); begin drops
// what an earlier transaction that did not commit left. Only purge deletes
// bodies and refs rows: the body and ref sweeps call forget when they
// delete any.
type knownRows struct {
	refs          map[wire.Ref]int64
	bodies        map[[32]byte]int64
	bytes         int64 // what refs and bodies cost, at most knownBytes
	pendingRefs   map[wire.Ref]int64
	pendingBodies map[[32]byte]int64
}

func newKnownRows() *knownRows {
	k := &knownRows{}
	k.forget()
	return k
}

// begin starts a write transaction: whatever the last one left pending
// did not commit.
func (k *knownRows) begin() {
	clear(k.pendingRefs)
	clear(k.pendingBodies)
}

// commit keeps what the transaction just committed found or wrote.
func (k *knownRows) commit() {
	for ref, id := range k.pendingRefs {
		if _, ok := k.refs[ref]; ok {
			continue
		}
		if cost := int64(len(ref.Type)+len(ref.Title)) + knownEntryBytes; k.bytes+cost <= knownBytes {
			k.refs[ref] = id
			k.bytes += cost
		}
	}
	for d, id := range k.pendingBodies {
		if _, ok := k.bodies[d]; ok {
			continue
		}
		if cost := int64(len(d)) + knownEntryBytes; k.bytes+cost <= knownBytes {
			k.bodies[d] = id
			k.bytes += cost
		}
	}
	k.begin()
}

// forget drops everything, for a transaction that deletes bodies or refs.
func (k *knownRows) forget() {
	k.refs, k.bodies, k.bytes = map[wire.Ref]int64{}, map[[32]byte]int64{}, 0
	k.pendingRefs, k.pendingBodies = map[wire.Ref]int64{}, map[[32]byte]int64{}
}

// refID is the refs id of ref if the writer knows it.
func (k *knownRows) refID(ref wire.Ref) (int64, bool) {
	if id, ok := k.refs[ref]; ok {
		return id, true
	}
	id, ok := k.pendingRefs[ref]
	return id, ok
}

// sawRef records ref's id in the open transaction.
func (k *knownRows) sawRef(ref wire.Ref, id int64) { k.pendingRefs[ref] = id }

// bodyID is the bodies id of the body with digest if the writer knows it.
func (k *knownRows) bodyID(digest []byte) (int64, bool) {
	d := [32]byte(digest)
	if id, ok := k.bodies[d]; ok {
		return id, true
	}
	id, ok := k.pendingBodies[d]
	return id, ok
}

// sawBody records the id of the body with digest in the open transaction.
func (k *knownRows) sawBody(digest []byte, id int64) { k.pendingBodies[[32]byte(digest)] = id }

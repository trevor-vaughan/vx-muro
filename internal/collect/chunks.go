package collect

import (
	"slices"
	"sort"
	"strings"
)

// chunkTarget is the number of blocks Load puts in a chunk. setBlock splits
// a chunk above 2*chunkTarget blocks and merges one below chunkTarget/4.
// Fixed, not configurable: the cost curve is flat around it.
const chunkTarget = 64

// chunk is a sorted, non-empty run of a type's blocks. A type's chunks,
// concatenated, are its blocks sorted by certname. Never mutated after
// publication, so a publish copies only the chunk it changes and the chunk
// slice; snapshots and staged views share every other chunk. A chunk owns
// its blocks array, so a view pinning it pins at most 2*chunkTarget block
// pointers.
type chunk struct {
	blocks []*block
	// tagSet is the union of blocks' tag sets.
	tagSet
}

// newChunk returns the chunk of blocks with their tag set.
func newChunk(blocks []*block) *chunk {
	return &chunk{blocks: blocks, tagSet: blocksTagSet(blocks)}
}

// chunksOf cuts blocks, sorted by certname, into chunks of chunkTarget, each
// in an array of its own. It returns nil for no block.
func chunksOf(blocks []*block) []*chunk {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]*chunk, 0, (len(blocks)+chunkTarget-1)/chunkTarget)
	for lo := 0; lo < len(blocks); lo += chunkTarget {
		out = append(out, newChunk(slices.Clone(blocks[lo:min(lo+chunkTarget, len(blocks))])))
	}
	return out
}

// setBlock returns chunks with certname's block replaced by b, b inserted in
// certname order, or, for b == nil, certname's block removed. It never
// mutates chunks or any chunk: the result shares every chunk it does not
// change. A chunk grown above 2*chunkTarget blocks splits into halves; a
// changed chunk left below chunkTarget/4 blocks (by a removal, or one of
// chunksOf's short last chunks by any change) merges with its right
// neighbour (the left, for the last chunk), and the merged chunk splits if
// above 2*chunkTarget. Tag sets: when the change can only add tags (an
// insert, or a replacement whose block holds every tag of the one it
// replaces) and the result does not split, the result's set is the old
// chunk's when that already holds b's tags (it is over, or b adds none and
// no merge happened), else the union of the old chunks' sets and b's. Any
// other change (a removal, a replacement dropping a tag, a split)
// recomputes the set from the blocks.
// It returns chunks itself when removing a block it does not hold, and nil
// when no block remains.
func setBlock(chunks []*chunk, certname string, b *block) []*chunk {
	if len(chunks) == 0 {
		if b == nil {
			return nil
		}
		return []*chunk{newChunk([]*block{b})}
	}
	// The chunk holding certname, or where it belongs: the first whose last
	// block is not before it, else the last chunk.
	ci := sort.Search(len(chunks), func(i int) bool {
		bs := chunks[i].blocks
		return bs[len(bs)-1].certname >= certname
	})
	ci = min(ci, len(chunks)-1)
	old := chunks[ci].blocks
	i, found := slices.BinarySearchFunc(old, certname, func(b *block, c string) int {
		return strings.Compare(b.certname, c)
	})
	var blocks []*block
	switch {
	case b != nil && found:
		blocks = slices.Clone(old)
		blocks[i] = b
	case b != nil:
		blocks = make([]*block, len(old)+1)
		copy(blocks, old[:i])
		blocks[i] = b
		copy(blocks[i+1:], old[i:])
	case found:
		blocks = make([]*block, len(old)-1)
		copy(blocks, old[:i])
		copy(blocks[i:], old[i+1:])
	default:
		return chunks
	}
	// Replace chunks[lo:hi] with the chunks made of blocks.
	lo, hi := ci, ci+1
	if len(blocks) < chunkTarget/4 && len(chunks) > 1 {
		if ci == len(chunks)-1 {
			lo = ci - 1
			blocks = slices.Concat(chunks[lo].blocks, blocks)
		} else {
			hi = ci + 2
			blocks = slices.Concat(blocks, chunks[ci+1].blocks)
		}
	}
	var made []*chunk
	switch {
	case len(blocks) == 0:
	case len(blocks) > 2*chunkTarget:
		half := len(blocks) / 2
		made = []*chunk{newChunk(slices.Clone(blocks[:half])), newChunk(slices.Clone(blocks[half:]))}
	case b != nil && (!found || (b.over || !old[i].over) && b.hasAll(old[i].tags)):
		// Only tags may be added: the old chunks' union plus b's is exact.
		cur := chunks[ci].tagSet
		if hi-lo == 1 && (cur.over || !b.over && cur.hasAll(b.tags)) {
			made = []*chunk{{blocks: blocks, tagSet: cur}}
			break
		}
		var u tagUnion
		for _, c := range chunks[lo:hi] {
			u.add(c.tagSet)
		}
		u.add(b.tagSet)
		made = []*chunk{{blocks: blocks, tagSet: u.set()}}
	default:
		made = []*chunk{newChunk(blocks)}
	}
	if len(chunks)-(hi-lo)+len(made) == 0 {
		return nil
	}
	return slices.Concat(chunks[:lo], made, chunks[hi:])
}

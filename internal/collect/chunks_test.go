package collect

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// checkChunks asserts cs holds exactly want's blocks (by certname and
// pointer), in order, within the chunk size bounds setBlock keeps, and that
// every chunk's and block's tag set equals a recomputation. Chunks never
// mutate, so with verified not nil it recomputes the sets of chunks not in
// verified only, and adds them.
func checkChunks(cs []*chunk, want []*block, verified map[*chunk]bool) {
	GinkgoHelper()
	var got []*block
	for _, c := range cs {
		if !verified[c] {
			s := blocksTagSet(c.blocks)
			Expect(sameTagSet(c.tagSet, s)).To(BeTrue(), "chunk from %s has tag set %+v, want %+v", c.blocks[0].certname, c.tagSet, s)
			for _, b := range c.blocks {
				s := rowsTagSet(b.rows)
				Expect(sameTagSet(b.tagSet, s)).To(BeTrue(), "block %s has tag set %+v, want %+v", b.certname, b.tagSet, s)
			}
			if verified != nil {
				verified[c] = true
			}
		}
		n := len(c.blocks)
		Expect(n).To(BeNumerically(">=", 1), "chunk of %d blocks, want 1..%d", n, 2*chunkTarget)
		Expect(n).To(BeNumerically("<=", 2*chunkTarget), "chunk of %d blocks, want 1..%d", n, 2*chunkTarget)
		if len(cs) > 1 {
			Expect(n).To(BeNumerically(">=", chunkTarget/4), "chunk of %d blocks among %d chunks, want at least %d", n, len(cs), chunkTarget/4)
		}
		got = append(got, c.blocks...)
	}
	Expect(got).To(HaveLen(len(want)), "block count")
	for i := range got {
		Expect(got[i]).To(BeIdenticalTo(want[i]), "block %d is %s (%p), want %s (%p)", i, got[i].certname, got[i], want[i].certname, want[i])
		if i > 0 {
			Expect(got[i-1].certname < got[i].certname).To(BeTrue(), "blocks %d and %d out of order: %s, %s", i-1, i, got[i-1].certname, got[i].certname)
		}
	}
	if len(want) == 0 {
		Expect(cs).To(BeNil(), "no block left but %d chunks, want nil", len(cs))
	}
}

// sameTagSet reports whether a and b are equal, nil tags and empty tags
// differing (as reflect.DeepEqual, without its cost).
func sameTagSet(a, b tagSet) bool {
	return a.over == b.over && (a.tags == nil) == (b.tags == nil) && slices.Equal(a.tags, b.tags)
}

// tagBlock is certname's block of one row tagged tags.
func tagBlock(certname string, tags []string) *block {
	rows := []entry{{Row: Row{Certname: certname, Resource: wire.Resource{Tags: tags}}}}
	return &block{certname: certname, rows: rows, tagSet: rowsTagSet(rows)}
}

// chunksRandomOps runs the chunk random-ops specs from chunksOf(blocks
// host0000..host<lo>), touching only certnames from host<lo> on.
func chunksRandomOps(lo int) {
	GinkgoHelper()
	rng := rand.New(rand.NewPCG(7, 11))
	// Common tags, plus a rare one on half the blocks, so replacing a block
	// often changes its chunk's union.
	randomTags := func() []string {
		var tags []string
		for _, tag := range []string{"a", "b", "Web"} {
			if rng.IntN(3) == 0 {
				tags = append(tags, tag)
			}
		}
		if rng.IntN(2) == 0 {
			tags = append(tags, fmt.Sprintf("r%d", rng.IntN(300)))
		}
		return tags
	}
	var model []*block
	if lo > 0 {
		for i := range lo + 1 {
			model = append(model, tagBlock(fmt.Sprintf("host%04d", i), randomTags()))
		}
	}
	cs := chunksOf(model)
	type saved struct {
		cs    []*chunk
		model []*block
	}
	var old *saved
	verified := map[*chunk]bool{}
	splits, merges := 0, 0
	for op := range 20000 {
		certname := fmt.Sprintf("host%04d", lo+rng.IntN(1000-lo))
		shrink := op/2500%2 == 1
		if shrink && len(model) > lo && rng.IntN(10) > 0 {
			certname = model[lo+rng.IntN(len(model)-lo)].certname
		}
		i, found := slices.BinarySearchFunc(model, certname, func(b *block, c string) int {
			return strings.Compare(b.certname, c)
		})
		remove := found && (shrink || rng.IntN(10) < 3)
		before := len(cs)
		if remove {
			cs = setBlock(cs, certname, nil)
			model = slices.Delete(model, i, i+1)
			if len(cs) < before && len(cs) > 0 {
				merges++
			}
		} else {
			tags := randomTags()
			if found && rng.IntN(2) == 0 {
				tags = model[i].rows[0].Resource.Tags
			}
			b := tagBlock(certname, tags)
			cs = setBlock(cs, certname, b)
			if found {
				model[i] = b
			} else {
				model = slices.Insert(model, i, b)
				if len(cs) > before && before > 0 {
					splits++
				}
			}
		}
		checkChunks(cs, model, verified)
		if op%100 == 99 {
			if old != nil {
				checkChunks(old.cs, old.model, verified)
			}
			old = &saved{cs: cs, model: slices.Clone(model)}
		}
	}
	Expect(splits).To(BeNumerically(">=", 10), "%d splits, %d merges: ops did not exercise both", splits, merges)
	Expect(merges).To(BeNumerically(">=", 10), "%d splits, %d merges: ops did not exercise both", splits, merges)
}

var _ = Describe("setBlock", func() {
	// The random-ops specs drive setBlock with random inserts, replacements and
	// removals against a sorted model, blocks tagged at random (half the
	// replacements keep the replaced block's tags). Phases of 2,500 ops
	// alternately grow the list and drain it (mostly removing present
	// certnames), so chunks split and merge. Every 100 ops it checks that the
	// snapshot taken 100 ops earlier is unchanged. After every op it checks the
	// current list, recomputing the tag sets of the chunks not seen before.
	// "from empty" uses certnames
	// host0000-host0999 and drains to no block at all; "small Load tail" starts
	// from chunksOf's 64+1 blocks host0000-host0064 and only touches certnames
	// after host0063, so the first op hits the one-block tail chunk.
	It("from empty", func() { chunksRandomOps(0) })
	It("small Load tail", func() { chunksRandomOps(chunkTarget) })
})

// chunksOf cuts sorted blocks into runs of chunkTarget, each run in an array
// of its own (a view pinning one chunk must not pin every block pointer of
// the type).
var _ = DescribeTable("chunksOf cuts",
	func(n, want int) {
		blocks := make([]*block, n)
		for i := range blocks {
			blocks[i] = &block{certname: fmt.Sprintf("host%04d", i)}
		}
		cs := chunksOf(blocks)
		Expect(cs).To(HaveLen(want), "chunksOf(%d blocks)", n)
		if n == 0 {
			Expect(cs).To(BeNil(), "chunksOf(0 blocks)")
		}
		var got []*block
		for _, c := range cs {
			Expect(len(c.blocks)).To(BeNumerically("<=", chunkTarget), "chunksOf(%d blocks): chunk of %d", n, len(c.blocks))
			Expect(&c.blocks[0]).ToNot(BeIdenticalTo(&blocks[len(got)]), "chunksOf(%d blocks): chunk shares the input array", n)
			got = append(got, c.blocks...)
		}
		Expect(slices.Equal(got, blocks)).To(BeTrue(), "chunksOf(%d blocks) does not concatenate to its input", n)
	},
	Entry("0 blocks", 0, 0),
	Entry("1 block", 1, 1),
	Entry("64 blocks", 64, 1),
	Entry("65 blocks", 65, 2),
	Entry("1000 blocks", 1000, 16),
)

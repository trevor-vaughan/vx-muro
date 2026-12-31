package wire

import (
	"bytes"
	"fmt"
	"runtime"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// reuseCatalog is a minimal valid catalog with n File resources, each
// contained by Class[main], whose titles carry tag so a leak between decodes
// shows up as a foreign title.
func reuseCatalog(n int, tag string) []byte {
	var b bytes.Buffer
	b.WriteString(`{"certname":"` + tag + `","version":"1","environment":"production","producer_timestamp":"2026-12-17T10:00:00.000Z","resources":[{"type":"Class","title":"main","tags":[],"exported":false,"parameters":{}}`)
	for i := range n {
		fmt.Fprintf(&b, `,{"type":"File","title":"%s-%d","tags":[],"exported":false,"parameters":{"k":"%s"}}`, tag, i, tag)
	}
	b.WriteString(`],"edges":[`)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"source":{"type":"Class","title":"main"},"target":{"type":"File","title":"%s-%d"},"relationship":"contains"}`, tag, i)
	}
	b.WriteString(`]}`)
	return b.Bytes()
}

// expectReuseCatalog asserts c holds exactly the catalog reuseCatalog(n, tag) describes.
func expectReuseCatalog(c Catalog, n int, tag string) {
	GinkgoHelper()
	Expect(c.Certname).To(Equal(tag))
	Expect(c.Resources).To(HaveLen(n + 1))
	Expect(c.Edges).To(HaveLen(n))
	for i := range n {
		Expect(c.Resources[i+1].Title).To(Equal(fmt.Sprintf("%s-%d", tag, i)))
		Expect(c.Edges[i].Target.Title).To(Equal(fmt.Sprintf("%s-%d", tag, i)))
	}
}

var _ = Describe("DecodeCatalog slice reuse", func() {
	DescribeTable("decoding in sequence gives each catalog its own result",
		func(first, second int) {
			c1, err := DecodeCatalog(bytes.NewReader(reuseCatalog(first, "first")))
			Expect(err).NotTo(HaveOccurred())
			c2, err := DecodeCatalog(bytes.NewReader(reuseCatalog(second, "second")))
			Expect(err).NotTo(HaveOccurred())
			expectReuseCatalog(c1, first, "first")
			expectReuseCatalog(c2, second, "second")
		},
		Entry("second shorter", 300, 5),
		Entry("second longer", 5, 300),
		Entry("second empty", 300, 0),
		Entry("past the pooling cap", 1<<16+100, 3),
	)

	DescribeTable("a decode that fails midway leaves nothing for the next one",
		func(damage func([]byte) []byte, wantErr string) {
			_, err := DecodeCatalog(bytes.NewReader(damage(reuseCatalog(300, "bad"))))
			Expect(err).To(MatchError(ContainSubstring(wantErr)))
			c, err := DecodeCatalog(bytes.NewReader(reuseCatalog(5, "good")))
			Expect(err).NotTo(HaveOccurred())
			expectReuseCatalog(c, 5, "good")
		},
		Entry("truncated in the edges", func(b []byte) []byte { return b[:len(b)-200] }, "invalid JSON"),
		Entry("edge to an absent resource", func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"title":"bad-299"}`), []byte(`"title":"absent"}`), 2)
		}, "absent resource"),
		Entry("duplicate resource", func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"title":"bad-299"`), []byte(`"title":"bad-298"`), 1)
		}, "duplicate resource"),
	)

	It("keeps only the last of a repeated resources key", func() {
		doc := reuseCatalog(5, "dup")
		doc = bytes.Replace(doc, []byte(`"resources":[`), []byte(`"resources":[{"type":"X","title":"gone","tags":[],"exported":false,"parameters":{}}],"resources":[`), 1)
		c, err := DecodeCatalog(bytes.NewReader(doc))
		Expect(err).NotTo(HaveOccurred())
		expectReuseCatalog(c, 5, "dup")
	})

	It("decodes concurrently, each result its own", func() {
		const workers = 8
		var wg sync.WaitGroup
		results := make([]Catalog, workers)
		errs := make([]error, workers)
		for w := range workers {
			wg.Go(func() {
				defer GinkgoRecover()
				for range 20 {
					results[w], errs[w] = DecodeCatalog(bytes.NewReader(reuseCatalog(50+w, fmt.Sprintf("w%d", w))))
					if errs[w] != nil {
						return
					}
				}
			})
		}
		wg.Wait()
		for w := range workers {
			Expect(errs[w]).NotTo(HaveOccurred())
			expectReuseCatalog(results[w], 50+w, fmt.Sprintf("w%d", w))
		}
	})

	DescribeTable("a take on an emptied pool is sized from the last catalog given",
		func(wantCap int, given ...int) {
			var p rawPool[rawEdge]
			for _, n := range given {
				p.give(make([]rawEdge, n, n+10))
			}
			p.free = nil              // what keeps nothing: the free list is cleared by hand ...
			for p.pool.Get() != nil { // ... and the pool as a GC does
			}
			s := p.take()
			Expect(s).To(BeEmpty())
			Expect(s).To(HaveCap(wantCap))
		},
		Entry("a catalog of 300", 300, 300),
		Entry("an empty catalog is not a hint", 0, 0),
		Entry("an oversized catalog is not a hint", 0, 1<<16+1),
		Entry("an oversized catalog leaves the earlier hint", 300, 300, 1<<16+1),
	)

	Describe("the free list", func() {
		It("returns a given slice cleared and empty", func() {
			var p rawPool[rawEdge]
			s := make([]rawEdge, 2, 40)
			s[1].relationship.text = "kept"
			p.give(s)
			got := p.take()
			Expect(got).To(BeEmpty())
			Expect(got).To(HaveCap(40))
			Expect(got[:2][1].relationship.text).To(BeEmpty())
		})

		It("never holds more than GOMAXPROCS slices", func() {
			var p rawPool[rawEdge]
			for range runtime.GOMAXPROCS(0) + 5 {
				p.give(make([]rawEdge, 1, 8))
			}
			Expect(p.free).To(HaveLen(runtime.GOMAXPROCS(0)))
		})

		DescribeTable("keeps a slice by its capacity",
			func(capacity, wantFree int) {
				var p rawPool[rawEdge]
				p.give(make([]rawEdge, 1, capacity))
				Expect(p.free).To(HaveLen(wantFree))
			},
			Entry("at the free list's limit", maxFreeRaw, 1),
			Entry("above it, which goes to the sync.Pool", maxFreeRaw+1, 0),
		)
	})
})

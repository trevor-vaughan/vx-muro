package wire

import (
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing/iotest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// catalogOf is a catalog of the given resources and edges, comma separated.
func catalogOf(resources, edges string) string {
	return `{"certname":"a","version":"1","environment":"e","producer_timestamp":"2026-12-16T10:00:00Z","resources":[` +
		resources + `],"edges":[` + edges + `]}`
}

func resourceOf(tags, params string) string {
	return `{"type":"A","title":"t","tags":[` + tags + `],"exported":true,"parameters":{` + params + `}}`
}

// many is 1,000 of format, each given its number.
func many(format string) string {
	var b strings.Builder
	for i := range 1_000 {
		fmt.Fprintf(&b, format, i)
	}
	return b.String()
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// heapInUse is the live heap after a full collection.
func heapInUse() int64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

func list(n int, element string) string {
	return strings.TrimSuffix(strings.Repeat(element+",", n), ",")
}

var _ = Describe("the limit on a catalog's items", func() {
	const oneEdge = `{"source":{"type":"A","title":"t"},"target":{"type":"A","title":"t"},"relationship":"before"}`

	// n items reach the limit; at n the document may still be refused, for
	// its duplicates.
	DescribeTable("refuses one item more than MaxCatalogOverhead holds",
		func(n int, doc func(n int) string) {
			_, err := DecodeCatalog(strings.NewReader(doc(n)))
			Expect(errors.Is(err, errCatalogTooLarge)).To(BeFalse(), "refused at the limit: %v", err)
			_, err = DecodeCatalog(strings.NewReader(doc(n + 1)))
			Expect(err).To(MatchError(errCatalogTooLarge))
		},
		Entry("resources", MaxCatalogOverhead/resourceOverhead,
			func(n int) string { return catalogOf(list(n, resourceOf("", "")), "") }),
		Entry("edges", (MaxCatalogOverhead-resourceOverhead)/edgeOverhead,
			func(n int) string { return catalogOf(resourceOf("", ""), list(n, oneEdge)) }),
		Entry("tags", (MaxCatalogOverhead-resourceOverhead)/tagOverhead,
			func(n int) string { return catalogOf(resourceOf(list(n, `"a"`), ""), "") }),
		Entry("parameters", (MaxCatalogOverhead-resourceOverhead)/memberOverhead,
			func(n int) string { return catalogOf(resourceOf("", list(n, `"":0`)), "") }),
		Entry("members of nested objects", (MaxCatalogOverhead-resourceOverhead-memberOverhead)/memberOverhead,
			func(n int) string { return catalogOf(resourceOf("", `"p":[`+list(n, `{"":0}`)+`]`), "") }),
	)

	// The last of repeated names wins, so an invalid element is no reason to
	// refuse the document until all of it is read.
	It("ignores an invalid element of an array that is given again", func() {
		doc := strings.Replace(catalogOf(resourceOf("", ""), oneEdge), `"resources"`, `"resources":[0,{}],"edges":[0,{}],"resources"`, 1)
		c, err := DecodeCatalog(strings.NewReader(doc))
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Resources).To(HaveLen(1))
		Expect(c.Edges).To(HaveLen(1))
	})
})

var _ = Describe("a document's size", func() {
	// The floor, the document's length over part, shows that the heap was
	// measured: without it a bad sample passes the bound.
	DescribeTable("covers what a decoded catalog holds",
		func(part int, doc func() string) {
			s := doc()
			before := heapInUse()
			c, err := DecodeCatalog(strings.NewReader(s))
			Expect(err).NotTo(HaveOccurred())
			held := heapInUse() - before
			size := CatalogSize(strings.NewReader(s))
			GinkgoWriter.Printf("%d bytes held, size %d\n", held, size)
			Expect(held).To(BeNumerically(">", len(s)/part), "measured too little")
			Expect(size).To(BeNumerically(">=", held))
			runtime.KeepAlive(c)
			runtime.KeepAlive(s)
		},
		Entry("resources", 2, func() string {
			var b strings.Builder
			for i := range 50_000 {
				fmt.Fprintf(&b, `{"type":"A","title":"%d","tags":[],"exported":false,"parameters":{}},`, i)
			}
			return catalogOf(strings.TrimSuffix(b.String(), ","), "")
		}),
		Entry("tags", 2, func() string {
			var b strings.Builder
			for i := range 200_000 {
				fmt.Fprintf(&b, `"%x",`, i)
			}
			return catalogOf(resourceOf(strings.TrimSuffix(b.String(), ","), ""), "")
		}),
		Entry("parameters", 2, func() string {
			var b strings.Builder
			for i := range 200_000 {
				fmt.Fprintf(&b, `"%x":0,`, i)
			}
			return catalogOf(resourceOf("", strings.TrimSuffix(b.String(), ",")), "")
		}),
		// One name of the hundred repeats is kept.
		Entry("parameters of a long name", 200, func() string {
			return catalogOf(resourceOf("", list(100, `"`+strings.Repeat("\xff", 10_000)+`":0`)), "")
		}),
		Entry("invalid UTF-8", 2, func() string {
			return catalogOf(resourceOf("", `"p":"`+strings.Repeat("\xff", 1_000_000)+`"`), "")
		}),
	)

	// Edges and nested parameter values take the most while the decoder still
	// has its scratch, so the heap is measured when it asks for rest, the end
	// of the document, not once the catalog is decoded.
	DescribeTable("covers what a catalog holds while it is decoded",
		func(doc func() string, rest string) {
			s := doc()
			body, found := strings.CutSuffix(s, rest)
			Expect(found).To(BeTrue(), "the document does not end in %s", rest)
			var held int64
			before := heapInUse()
			c, err := DecodeCatalog(io.MultiReader(strings.NewReader(body), readerFunc(func(p []byte) (int, error) {
				held = heapInUse() - before
				return copy(p, rest), io.EOF
			})))
			Expect(err).NotTo(HaveOccurred())
			size := CatalogSize(strings.NewReader(s))
			GinkgoWriter.Printf("%d bytes held, size %d\n", held, size)
			Expect(held).To(BeNumerically(">", len(s)/2), "measured too little")
			Expect(size).To(BeNumerically(">=", held))
			runtime.KeepAlive(c)
			runtime.KeepAlive(s)
		},
		Entry("many edges between two resources", func() string {
			other := strings.Replace(resourceOf("", ""), `"t"`, `"u"`, 1)
			const edge = `{"source":{"type":"A","title":"t"},"target":{"type":"A","title":"u"},"relationship":"before"}`
			return catalogOf(resourceOf("", "")+","+other, list(100_000, edge))
		}, "]}"),
		Entry("nested objects in one parameter", func() string {
			var b strings.Builder
			for i := range 100_000 {
				fmt.Fprintf(&b, `"%x":{"a":{}},`, i)
			}
			return catalogOf(resourceOf("", `"p":{`+strings.TrimSuffix(b.String(), ",")+`}`), "")
		}, `}}}],"edges":[]}`),
	)

	// The longest certname DecodeDeactivate reads, in invalid UTF-8, measured
	// when the decoder has read to the end and still holds its buffer.
	It("covers what decoding a deactivation holds", func() {
		doc := `{"producer_timestamp":"2026-12-16T10:00:00Z","certname":"` + strings.Repeat("\xff", 60_000) + `"}`
		var held int64
		before := heapInUse()
		d, err := DecodeDeactivate(io.MultiReader(strings.NewReader(doc), readerFunc(func([]byte) (int, error) {
			held = heapInUse() - before
			return 0, io.EOF
		})))
		Expect(err).NotTo(HaveOccurred())
		size := DocumentSize(strings.NewReader(doc))
		GinkgoWriter.Printf("%d bytes held, size %d\n", held, size)
		Expect(held).To(BeNumerically(">", len(doc)), "measured too early")
		Expect(size).To(BeNumerically(">=", held))
		runtime.KeepAlive(d)
		runtime.KeepAlive(doc)
	})

	It("charges a document for its text and its longest string", func() {
		// 31 bytes, 16 of them outside ASCII, which count three times: 63 of
		// text. The longest stretch between quotes is the 16 bytes of é, as
		// 48, and the closing quote.
		Expect(DocumentSize(strings.NewReader(`{"certname":"éééééééé"}`))).To(Equal(int64(4*63 + 7*49)))
	})

	// Facts hold the most just before their object ends, so that is when the
	// heap is measured, not once they are decoded.
	DescribeTable("covers what facts hold while they are decoded",
		func(values, rest string) {
			doc := `{"certname":"h","environment":"e","producer":"p","producer_timestamp":"2026-12-16T10:00:00Z","values":{` + values
			rest += "}}"
			heldAtEnd := func(decode func(io.Reader)) (held int64) {
				before := heapInUse()
				decode(io.MultiReader(strings.NewReader(doc), readerFunc(func(p []byte) (int, error) {
					held = heapInUse() - before
					return copy(p, rest), io.EOF
				})))
				return held
			}
			var size int64
			sizing := heldAtEnd(func(r io.Reader) { size = FactsSize(r) })
			held := heldAtEnd(func(r io.Reader) {
				_, err := DecodeFacts(r)
				Expect(err).NotTo(HaveOccurred())
			})
			scan := FactsScanSize(strings.NewReader(doc + rest))
			GinkgoWriter.Printf("%d bytes held, size %d; %d to find it, bound %d\n", held, size, sizing, scan)
			Expect(held).To(BeNumerically(">", (len(doc)+len(rest))/2), "measured too little")
			Expect(size).To(BeNumerically(">=", held))
			Expect(scan).To(BeNumerically(">=", sizing))
			runtime.KeepAlive(doc)
		},
		Entry("long names", many(`"%d`+strings.Repeat("n", 10_000)+`":0,`), `"":0`),
		Entry("long names that each enclose an object", many(`"%d`+strings.Repeat("n", 10_000)+`":{"a":0},`), `"":0`),
		Entry("the same in invalid UTF-8", many(`"%d`+strings.Repeat("\xff", 10_000)+`":{"a":0},`), `"":0`),
		Entry("long names within each other",
			strings.Repeat(`"`+strings.Repeat("n", 100_000)+`":{`, MaxNesting), `"a":0`+strings.Repeat("}", MaxNesting)),
		Entry("one long value", `"v":"`+strings.Repeat("\xff", 1_000_000), `"`),
	)

	It("is at least the bytes read, for facts whose leaves are few", func() {
		doc := `{"certname":"h","values":{},"package_inventory":[` + list(10_000, `["a","1","rpm"]`) + `]}`
		Expect(FactsSize(strings.NewReader(doc))).To(Equal(int64(len(doc))))
	})

	// The names of a resource's parameters are held together while it is read:
	// many of 10 KB took 2.7 times what their own lengths account for.
	It("counts a resource of many long names as one long string", func() {
		name := strings.Repeat("\xff", 10_000)
		many := catalogOf(resourceOf("", list(100, `"`+name+`":0`)), "")
		one := catalogOf(resourceOf("", `"`+strings.Repeat(name, 100)+`":0`), "")
		Expect(CatalogSize(strings.NewReader(many))).To(BeNumerically(">=", CatalogSize(strings.NewReader(one))))
	})

	DescribeTable("measures the largest element",
		func(doc, element string) {
			s := &sizeReader{r: iotest.OneByteReader(strings.NewReader(doc))}
			_, err := io.Copy(io.Discard, s)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.largestElement()).To(Equal(int64(len(element) - 1)))
		},
		Entry("the larger of two", `{"r":[{"a":[1,{}]},{"b":2}],"c":"long enough to matter"}`, `{"a":[1,{}]}`),
		Entry("brackets in strings", `{"r":[{"a":"]}\"]}"},{"b":2}]}`, `{"a":"]}\"]}"}`),
		Entry("cut short", `{"r":[{"a":1},{"b":[222`, `{"b":[222x`),
	)

	// Escaped quotes do not end a string, however the reads fall.
	DescribeTable("measures the longest string",
		func(doc string, longest, text, items int) {
			for _, one := range []bool{false, true} {
				s := &sizeReader{r: strings.NewReader(doc)}
				if one {
					s.r = iotest.OneByteReader(s.r)
				}
				buf := make([]byte, 64)
				for {
					if _, err := s.Read(buf); err != nil {
						break
					}
				}
				Expect(s.longestString()).To(Equal(int64(longest)), "longest")
				Expect(s.text()).To(Equal(int64(text)), "text")
				Expect(s.items).To(Equal(int64(items)), "items")
			}
		},
		Entry("plain", `{"abcde":1}`, 6, 11, 1),
		Entry("escaped quotes", `["a\"b\"c"]`, 8, 11, 1),
		Entry("an escaped backslash before the closing quote", `["abc\\","d"]`, 6, 13, 2),
		Entry("outside ASCII", "[\"\u2028\"]", 10, 13, 1),
		Entry("a long number", `[123456789]`, 11, 11, 1),
	)
})

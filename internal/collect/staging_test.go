package collect

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newTestStaging(timeout time.Duration) (*Staging, *fakeClock) {
	c := &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	return NewStaging(timeout, c.now), c
}

// record stages a collection by certname of typ, filtered on tag (one
// letter), answered with digest from an empty view.
func record(s *Staging, certname, typ, tag, digest string) {
	GinkgoHelper()
	f, err := ParseFilter(`["=","tag","` + tag + `"]`)
	Expect(err).NotTo(HaveOccurred())
	s.Record(Query{Type: typ, ExcludeHost: certname, Filter: f}, digest, View{}, nil)
}

// collected is the body digest of the copy of r a collecting catalog holds.
func collected(r wire.Resource) string {
	GinkgoHelper()
	return r.Collected().BodyDigest()
}

// heapInUse is the live heap after a full collection.
func heapInUse() int64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.HeapAlloc)
}

var _ = Describe("Staging", func() {
	It("Take removes records and isolates hosts", func() {
		s, _ := newTestStaging(10 * time.Minute)
		record(s, "a", "Sshkey", "f", "d1")
		record(s, "b", "Sshkey", "f", "d2")
		got := s.Staged("a").Take()
		Expect(got).To(HaveLen(1))
		Expect(got[0].Certname).To(Equal("a"))
		Expect(got[0].Digest).To(Equal("d1"))
		again := s.Staged("a").Take()
		Expect(again).NotTo(BeNil(), "second Take(a)")
		Expect(again).To(BeEmpty(), "second Take(a)")
		Expect(s.Staged("b").Take()).To(HaveLen(1), "Take(b), want its record kept")
	})

	It("dedupes with the latest winning", func() {
		s, _ := newTestStaging(10 * time.Minute)
		record(s, "a", "Sshkey", "f", "old")
		record(s, "a", "Sshkey", "f", "new")
		record(s, "a", "Sshkey", "g", "other")
		record(s, "a", "File", "f", "file")
		var got []string
		for _, r := range s.Staged("a").Take() {
			got = append(got, r.Type+r.Filter+"="+r.Digest)
		}
		Expect(got).To(Equal([]string{`File["=","tag","f"]=file`, `Sshkey["=","tag","f"]=new`, `Sshkey["=","tag","g"]=other`}))
	})

	It("drops timed-out records", func() {
		s, c := newTestStaging(10 * time.Minute)
		record(s, "a", "Sshkey", "f", "d")
		record(s, "b", "Sshkey", "f", "d")
		c.t = c.t.Add(11 * time.Minute)
		got := s.Staged("a").Take()
		Expect(got).NotTo(BeNil(), "expired Take")
		Expect(got).To(BeEmpty(), "expired Take")
		record(s, "c", "Sshkey", "f", "d")
		s.Sweep()
		Expect(s.staged).To(HaveLen(1), "after Sweep, want only c")
		Expect(s.Staged("b").Take()).To(BeEmpty(), "swept record survived")
	})

	It("is safe for concurrent use", func() {
		s, _ := newTestStaging(time.Minute)
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				host := fmt.Sprint("h", i%2)
				for range 200 {
					s.Record(Query{Type: "T", ExcludeHost: host}, "d", View{}, nil)
					s.Staged(host).Take()
					s.Sweep()
				}
			}()
		}
		wg.Wait()
	})

	// Take gives each staged record each resource the query returned and the
	// digest of its collected copy. The asking host's own exports are left
	// out. Two exporters of one (type, title) whose copies differ leave that
	// ref unmatched (""), so the catalog path cannot elide it.
	It("keeps the matched set", func() {
		ra := res("Sshkey", "a", nil, map[string]any{"key": "A"})
		rb := res("Sshkey", "b", nil, map[string]any{"key": "B"})
		same := res("Sshkey", "same", nil, map[string]any{"key": "S"})
		idx := NewIndex()
		idx.Apply(store.ExportDelta{Certname: "a", Upserts: []wire.Resource{ra}})
		idx.Apply(store.ExportDelta{Certname: "b", Upserts: []wire.Resource{rb}})
		idx.Apply(store.ExportDelta{Certname: "c", Upserts: []wire.Resource{res("Sshkey", "own", nil, nil)}})
		idx.Apply(store.ExportDelta{Certname: "x", Upserts: []wire.Resource{res("Sshkey", "dup", nil, map[string]any{"key": "1"}), same}})
		idx.Apply(store.ExportDelta{Certname: "y", Upserts: []wire.Resource{res("Sshkey", "dup", nil, map[string]any{"key": "2"}), same}})
		s, _ := newTestStaging(10 * time.Minute)
		q := Query{Type: "Sshkey", ExcludeHost: "c"}
		view := idx.View(q.Type)
		rows, digest, err := view.Collect(context.Background(), q)
		Expect(err).NotTo(HaveOccurred())
		s.Record(q, digest, view, rows)
		got := s.Staged("c").Take()
		Expect(got).To(HaveLen(1))
		Expect(got[0].Digest).To(Equal(digest))
		want := map[wire.Ref]string{{Type: "Sshkey", Title: "a"}: collected(ra), {Type: "Sshkey", Title: "b"}: collected(rb),
			{Type: "Sshkey", Title: "dup"}: "", {Type: "Sshkey", Title: "same"}: collected(same)}
		Expect(got[0].Matched).To(Equal(want), "Matched")
	})

	// Writes to the index between the query and Take do not change the
	// matched set: it is the rows the host was sent, as the record's digest
	// covers them.
	It("keeps the matched set that was sent", func() {
		old := res("Sshkey", "k", nil, map[string]any{"key": "old"})
		idx := NewIndex()
		idx.Apply(store.ExportDelta{Certname: "a", Upserts: []wire.Resource{old, res("Sshkey", "gone", nil, nil)}})
		s, _ := newTestStaging(10 * time.Minute)
		q := Query{Type: "Sshkey", ExcludeHost: "c"}
		view := idx.View(q.Type)
		sent, digest, err := view.Collect(context.Background(), q)
		Expect(err).NotTo(HaveOccurred())
		s.Record(q, digest, view, sent)
		idx.Apply(store.ExportDelta{Certname: "a", Deletes: []wire.Ref{{Type: "Sshkey", Title: "gone"}},
			Upserts: []wire.Resource{res("Sshkey", "k", nil, map[string]any{"key": "new"}), res("Sshkey", "added", nil, nil)}})
		idx.Apply(store.ExportDelta{Certname: "b", Upserts: []wire.Resource{res("Sshkey", "other", nil, nil)}})
		got := s.Staged("c").Take()
		Expect(got).To(HaveLen(1))
		want := map[wire.Ref]string{}
		for _, r := range sent {
			want[r.Resource.Ref()] = r.CollectedDigest
		}
		Expect(want).To(HaveLen(2), "sent")
		Expect(want[wire.Ref{Type: "Sshkey", Title: "k"}]).To(Equal(collected(old)), "sent")
		Expect(got[0].Matched).To(Equal(want), "Matched, want what was sent")
		_, now := collectFrom(idx, q)
		Expect(now).NotTo(Equal(digest), "the index did not change")
	})

	// What a staged record keeps does not grow with the rows its query
	// returned. 100 hosts each collecting 2,000 rows would keep 200,000 rows
	// (over 30 MB) if records held them.
	It("retains no rows", func() {
		const exporters, perExporter, collectors = 20, 100, 100
		idx := NewIndex()
		for e := range exporters {
			d := store.ExportDelta{Certname: fmt.Sprintf("e%02d", e), Environment: "production"}
			for i := range perExporter {
				d.Upserts = append(d.Upserts, res("Sshkey", fmt.Sprintf("e%02d-%d", e, i), []string{"ssh"}, map[string]any{"key": "AAAA"}))
			}
			idx.Apply(d)
		}
		s, _ := newTestStaging(10 * time.Minute)
		before := heapInUse()
		for c := range collectors {
			q := Query{Type: "Sshkey", ExcludeHost: fmt.Sprintf("c%03d", c)}
			view := idx.View(q.Type)
			rows, digest, err := view.Collect(context.Background(), q)
			Expect(err).NotTo(HaveOccurred())
			s.Record(q, digest, view, rows)
		}
		retained := heapInUse() - before
		runtime.KeepAlive(s)
		runtime.KeepAlive(idx)
		limit := int64(collectors * 4096)
		Expect(retained).To(BeNumerically("<=", limit),
			"%d staged records retain %d bytes, want at most %d (independent of the %d rows each matched)",
			collectors, retained, limit, exporters*perExporter)
	})

	It("reports its length", func() {
		s, c := newTestStaging(10 * time.Minute)
		Expect(s.Len()).To(BeZero(), "empty Len")
		record(s, "a", "Sshkey", "f", "d")
		record(s, "b", "Sshkey", "f", "d")
		Expect(s.Len()).To(Equal(2), "Len after two records")
		s.Staged("a").Take()
		Expect(s.Len()).To(Equal(1), "Len after Take(a)")
		c.t = c.t.Add(11 * time.Minute)
		s.Sweep()
		Expect(s.Len()).To(BeZero(), "Len after Sweep past the timeout")
	})

	// Records staged while other hosts' catalogs keep changing the type pin
	// what each publish copied (a chunk slice and the chunk it touched) and
	// the block it superseded, not a list of every exporting host's block.
	// 400 publishes over 4,096 exporters would pin 400 x 4,096 x 8 bytes
	// (12.5 MiB) of block lists without chunking.
	It("pins bounded memory under churn", func() {
		const hosts, publishes = 4096, 400
		sshkey := func(c, key string) wire.Resource {
			return res("Sshkey", c, []string{"sshkey"}, map[string]any{"key": key})
		}
		m := make(map[string]store.ExportDelta, hosts)
		for h := range hosts {
			c := fmt.Sprintf("host%04d", h)
			m[c] = store.ExportDelta{Certname: c, Environment: "production", Upserts: []wire.Resource{sshkey(c, "old")}}
		}
		idx := NewIndex()
		idx.Load(m)
		deltas := make([]store.ExportDelta, publishes)
		for i := range deltas {
			c := fmt.Sprintf("host%04d", i*hosts/publishes)
			deltas[i] = store.ExportDelta{Certname: c, Environment: "production", Upserts: []wire.Resource{sshkey(c, "new")}}
		}
		s, _ := newTestStaging(10 * time.Minute)
		before := heapInUse()
		for i, d := range deltas {
			idx.Apply(d)
			q := Query{Type: "Sshkey", ExcludeHost: fmt.Sprintf("c%03d", i)}
			view := idx.View(q.Type)
			rows, digest, err := view.Collect(context.Background(), q)
			Expect(err).NotTo(HaveOccurred())
			s.Record(q, digest, view, rows)
		}
		retained := heapInUse() - before
		runtime.KeepAlive(s)
		runtime.KeepAlive(idx)
		limit := int64(publishes*6<<10 + publishes*2<<10)
		Expect(retained).To(BeNumerically("<=", limit), "%d records staged across %d publishes retain %d bytes, want at most %d", publishes, publishes, retained, limit)
	})

	// A record's matched set is what the host was sent even after its type's
	// chunks were split, merged and emptied, and its certnames came back
	// with other exports.
	It("keeps the matched set across churn", func() {
		sshkey := func(c, key string) store.ExportDelta {
			return store.ExportDelta{Certname: c, Environment: "production",
				Upserts: []wire.Resource{res("Sshkey", c, []string{"sshkey"}, map[string]any{"key": key})}}
		}
		host := func(h int) string { return fmt.Sprintf("host%04d", h) }
		m := map[string]store.ExportDelta{}
		for h := 0; h < 1200; h += 4 {
			m[host(h)] = sshkey(host(h), "v1")
		}
		idx := NewIndex()
		idx.Load(m)
		s, _ := newTestStaging(10 * time.Minute)
		q := mustParse(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","host0012"]],["=","tag","sshkey"]]`)
		view := idx.View(q.Type)
		sent, digest, err := view.Collect(context.Background(), q)
		Expect(err).NotTo(HaveOccurred())
		s.Record(q, digest, view, sent)
		chunks := func() int { return len((*idx.snap.Load())["Sshkey"]) }

		loaded := chunks()
		for h := range 1200 {
			if h%4 != 0 {
				idx.Apply(sshkey(host(h), "v2"))
			}
		}
		grown := chunks()
		Expect(grown).To(BeNumerically(">", loaded), "no chunk split: %d chunks after Load, %d after 900 inserts", loaded, grown)
		for h := range 1000 {
			idx.RemoveHost(host(h))
		}
		drained := chunks()
		Expect(drained).NotTo(BeZero(), "no chunk merged: %d chunks, then %d after 1,000 removals", grown, drained)
		Expect(drained).To(BeNumerically("<", grown), "no chunk merged: %d chunks, then %d after 1,000 removals", grown, drained)
		for h := 1000; h < 1200; h++ {
			idx.RemoveHost(host(h))
		}
		Expect(idx.Types()).NotTo(ContainElement("Sshkey"), "type still in the index after every host left")
		for h := 0; h < 1200; h += 4 {
			idx.Apply(sshkey(host(h), "v3"))
		}

		want := map[wire.Ref]string{}
		for _, r := range sent {
			want[r.Resource.Ref()] = r.CollectedDigest
		}
		Expect(want).To(HaveLen(299), "sent rows")
		got := s.Staged("host0012").Take()
		Expect(got).To(HaveLen(1))
		Expect(got[0].Digest).To(Equal(digest))
		Expect(got[0].Matched).To(Equal(want), "Matched = %d refs, want the %d sent", len(got[0].Matched), len(want))
	})
})

var _ = Describe("the limit on staged records", func() {
	// stage stages, for certname, a query of a filter of about half a megabyte
	// that no other i has.
	stage := func(s *Staging, certname string, i int) bool {
		GinkgoHelper()
		f, err := ParseFilter(fmt.Sprintf(`["=","title","%d%s"]`, i, strings.Repeat("x", 1<<19)))
		Expect(err).NotTo(HaveOccurred())
		return s.Record(Query{Type: "Sshkey", ExcludeHost: certname, Filter: f}, "d", View{}, nil)
	}
	// fill stages such queries for certname until one is refused, and returns
	// how many were not.
	fill := func(s *Staging, certname string) int {
		GinkgoHelper()
		for i := range maxStagedBytes >> 19 {
			if !stage(s, certname, i) {
				return i
			}
		}
		Fail("the limit was never reached")
		return 0
	}

	It("counts the names, the filter and its terms", func() {
		count := func(certname, typ, filter string) int64 {
			s, _ := newTestStaging(10 * time.Minute)
			f, err := ParseFilter(filter)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.Record(Query{Type: typ, ExcludeHost: certname, Filter: f}, "d", View{}, nil)).To(BeTrue())
			return s.bytes
		}
		tag := `["=","tag","f"]`
		one := count("a", "File", tag)
		Expect(one).To(BeNumerically(">", recordBytes))
		Expect(count("host", "Sshkey", tag) - one).To(Equal(int64(len("hostSshkey") - len("aFile"))))
		Expect(count("a", "File", `["=","tag","fff"]`)).To(BeNumerically(">", one))
		// As long, but in more terms.
		Expect(count("a", "File", `["or",`+tag+","+tag+`]`)).To(BeNumerically(">", count("a", "File", `["=","tag","`+strings.Repeat("f", 25)+`"]`)))
	})

	It("refuses a record over it, and evicts none", func() {
		s, _ := newTestStaging(10 * time.Minute)
		n := fill(s, "a")
		Expect(s.bytes).To(BeNumerically("<=", maxStagedBytes))
		Expect(s.bytes).To(BeNumerically(">", maxStagedBytes-2<<20), "refused with room left")
		Expect(stage(s, "b", 0)).To(BeFalse(), "another host's record")
		Expect(s.Len()).To(Equal(n))
		Expect(s.Staged("b").Take()).To(BeEmpty(), "a refused record was staged")
		Expect(s.Staged("a").Take()).To(HaveLen(n))
	})

	It("counts a record staged again once, and always takes it", func() {
		s, _ := newTestStaging(10 * time.Minute)
		record(s, "a", "Sshkey", "f", "old")
		one := s.bytes
		record(s, "a", "Sshkey", "f", "new")
		Expect(s.bytes).To(Equal(one))
		n := fill(s, "a")
		full := s.bytes
		Expect(stage(s, "a", 0)).To(BeTrue(), "a repeated query when full")
		Expect(s.bytes).To(Equal(full))
		Expect(s.Len()).To(Equal(n + 1))
	})

	It("drops expired records before it refuses one", func() {
		s, c := newTestStaging(10 * time.Minute)
		fill(s, "a")
		c.t = c.t.Add(11 * time.Minute)
		Expect(stage(s, "b", 0)).To(BeTrue())
		Expect(s.Len()).To(Equal(1), "the expired records are gone")
	})

	DescribeTable("gives back what a record took",
		func(remove func(*Staging, *fakeClock)) {
			s, c := newTestStaging(10 * time.Minute)
			record(s, "a", "Sshkey", "f", "d")
			record(s, "a", "Sshkey", "g", "d")
			record(s, "a", "Sshkey", "f", "again")
			remove(s, c)
			Expect(s.Len()).To(BeZero())
			Expect(s.bytes).To(BeZero())
		},
		Entry("taken", func(s *Staging, _ *fakeClock) { s.Staged("a").Take() }),
		Entry("dropped", func(s *Staging, _ *fakeClock) { s.Staged("a").Drop() }),
		Entry("swept", func(s *Staging, c *fakeClock) {
			c.t = c.t.Add(11 * time.Minute)
			s.Sweep()
		}),
		Entry("taken twice", func(s *Staging, _ *fakeClock) {
			first, second := s.Staged("a"), s.Staged("a")
			first.Take()
			second.Take()
		}),
		Entry("staged anew in between", func(s *Staging, _ *fakeClock) {
			first := s.Staged("a")
			record(s, "a", "Sshkey", "f", "new")
			first.Take()
			s.Staged("a").Take()
		}),
	)

	// What is counted must not be less than what is kept, whatever the filter,
	// but for the allocator's rounding of long strings.
	DescribeTable("counts at least what a record keeps",
		func(records int, filter string) {
			s, _ := newTestStaging(10 * time.Minute)
			before := heapInUse()
			for i := range records {
				q := mustParse(fmt.Sprintf(`["and",["=","type","Nagios_service"],["=","exported",true],["not",["=","certname","host%05d.example.com"]],%s]`, i, filter))
				Expect(s.Record(q, fmt.Sprintf("%064x", i), View{}, nil)).To(BeTrue())
			}
			held := heapInUse() - before
			GinkgoWriter.Printf("%d bytes held for each record, %d counted\n", held/int64(records), s.bytes/int64(records))
			Expect(held).To(BeNumerically("<=", s.bytes+s.bytes/100))
			runtime.KeepAlive(s)
		},
		Entry("an ordinary filter", 20_000, `["and",["=","tag","monitored"],["=",["parameter","ensure"],"present"]]`),
		Entry("one long title", 10, `["=","title","`+strings.Repeat("x", 900_000)+`"]`),
		Entry("very many tiny terms", 5, `["or"`+strings.Repeat(`,["=","tag",""]`, 60_000)+`]`),
		Entry("very many tiny parameters", 5, `["or"`+strings.Repeat(`,["=",["parameter",""],0]`, 36_000)+`]`),
		Entry("a chain of tiny terms", 40, strings.Repeat(`["or",`, 9_000)+`["=","tag",""]`+strings.Repeat(`,["=","tag",""]]`, 9_000)),
		Entry("many small joins", 5, `["or"`+strings.Repeat(`,["or",["=","tag",""],["=","tag",""]]`, 25_000)+`]`),
		Entry("many operators", 40, nots(9_900, `["=","tag",""]`)),
	)
})

var _ = Describe("Staged", func() {
	// exports returns an index of n exports whose titles end in tail, and a
	// staging in which c has asked for all of them queries times.
	exports := func(n, queries int, tail string) (*Index, *Staging) {
		var up []wire.Resource
		for i := range n {
			up = append(up, res("Sshkey", fmt.Sprint(i, tail), nil, nil))
		}
		idx := NewIndex()
		idx.Apply(store.ExportDelta{Certname: "a", Upserts: up})
		s, _ := newTestStaging(10 * time.Minute)
		for i := range queries {
			f, err := ParseFilter(fmt.Sprintf(`["not",["=","title","none%d"]]`, i))
			Expect(err).NotTo(HaveOccurred())
			q := Query{Type: "Sshkey", ExcludeHost: "c", Filter: f}
			view := idx.View(q.Type)
			rows, digest, err := view.Collect(context.Background(), q)
			Expect(err).NotTo(HaveOccurred())
			Expect(rows).To(HaveLen(n))
			s.Record(q, digest, view, rows)
		}
		return idx, s
	}

	// What Take returns holds each record's filter text.
	It("counts the filter text of each record", func() {
		size := func(tag string) int64 {
			s, _ := newTestStaging(10 * time.Minute)
			record(s, "a", "Sshkey", tag, "d1")
			record(s, "a", "File", tag, "d2")
			return s.Staged("a").Size
		}
		Expect(size(strings.Repeat("x", 100_001)) - size("x")).To(Equal(int64(2 * 100_000)))
	})

	// A map doubles as it grows, so the worst is just after it has.
	DescribeTable("knows beforehand what Take returns takes, whatever the exports do meanwhile",
		func(n int) {
			const queries = 40
			idx, s := exports(n, queries, "")
			staged := s.Staged("c")
			idx.RemoveHost("a")
			var up []wire.Resource
			for i := range 3 * n {
				up = append(up, res("Sshkey", fmt.Sprint("new", i), nil, nil))
			}
			idx.Apply(store.ExportDelta{Certname: "b", Upserts: up})
			before := heapInUse()
			took := staged.Take()
			held := heapInUse() - before
			Expect(took).To(HaveLen(queries))
			Expect(took[0].Matched).To(HaveLen(n))
			Expect(held).To(BeNumerically("<=", staged.Size), "held by %d matched sets of %d", queries, n)
			GinkgoWriter.Printf("%d held, %d charged\n", held, staged.Size)
			runtime.KeepAlive(took)
			runtime.KeepAlive(idx)
			runtime.KeepAlive(s)
		},
		Entry("none", 0), Entry("one", 1), Entry("nine", 9), Entry("before growing", 896), Entry("after growing", 897),
		Entry("many tables", 7300), Entry("more", 9000),
	)

	It("leaves out what another took, and what was staged since", func() {
		s, _ := newTestStaging(10 * time.Minute)
		record(s, "a", "Sshkey", "f", "old")
		record(s, "a", "Sshkey", "g", "kept")
		first, second := s.Staged("a"), s.Staged("a")
		record(s, "a", "Sshkey", "f", "new")
		got := first.Take()
		Expect(got).To(HaveLen(1))
		Expect(got[0].Digest).To(Equal("kept"))
		Expect(second.Take()).To(BeEmpty())
		later := s.Staged("a").Take()
		Expect(later).To(HaveLen(1))
		Expect(later[0].Digest).To(Equal("new"))
	})
})

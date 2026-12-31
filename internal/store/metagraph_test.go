package store

import (
	"context"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// collectedCopy is the copy of export e a collecting catalog holds, and its
// body digest, as collect.Index computes it for the matched set.
func collectedCopy(t testing.TB, e wire.Resource) (wire.Resource, string) {
	t.Helper()
	c := e.Collected()
	d := c.BodyDigest()
	return c, d
}

// matched is a staged record of certname's collection of typ with no
// filter, which returned exports.
func matched(t testing.TB, certname, typ string, exports ...wire.Resource) CollectionRecord {
	t.Helper()
	r := rec(certname, typ, "", dg(certname+typ))
	r.Matched = map[wire.Ref]string{}
	for _, e := range exports {
		_, d := collectedCopy(t, e)
		r.Matched[e.Ref()] = d
	}
	return r
}

func replaceRecs(t testing.TB, s *Store, c wire.Catalog, recs []CollectionRecord) CatalogResult {
	t.Helper()
	r, err := s.ReplaceCatalog(context.Background(), soon(), c, recs, nil)
	Expect(err).NotTo(HaveOccurred(), "ReplaceCatalog: %v", err)
	return r
}

func rowCount(t testing.TB, s *Store) int64 {
	t.Helper()
	var n int64
	err := s.read.QueryRow(`SELECT count(*) FROM host_resources`).Scan(&n)
	Expect(err).NotTo(HaveOccurred())
	Expect(s.ResourceCount()).To(BeEquivalentTo(n), "ResourceCount %d, rows %d", s.ResourceCount(), n)
	return n
}

// collectorCatalog is a collecting host's catalog: Class[main] contains a
// local File[/x] and each collected copy, and every copy is before File[/x]
// (Sshkey <<| |>> -> File['/x']).
func collectorCatalog(certname string, ts time.Time, local []wire.Resource, collected ...wire.Resource) wire.Catalog {
	main := wire.Ref{Type: "Class", Title: "main"}
	file := wire.Ref{Type: "File", Title: "/x"}
	rs := append([]wire.Resource{
		{Type: "Class", Title: "main", Tags: []string{"class"}},
		{Type: "File", Title: "/x", Tags: []string{"file"}, File: "/site.pp", Line: 1},
	}, local...)
	es := []wire.Edge{edge(main, file, "contains")}
	for _, r := range local {
		es = append(es, edge(main, r.Ref(), "contains"))
	}
	for _, r := range collected {
		rs = append(rs, r)
		es = append(es, edge(main, r.Ref(), "contains"), edge(r.Ref(), file, "before"))
	}
	return catalog(certname, ts, rs, es)
}

var memberEdgesWant = []MemberEdge{
	{Relationship: "before", MemberIsSource: true, Other: wire.Ref{Type: "File", Title: "/x"}},
	{Relationship: "contains", MemberIsSource: false, Other: wire.Ref{Type: "Class", Title: "main"}},
}

func sortedRefKeys(m map[wire.Ref]wire.Resource) []wire.Ref {
	var out []wire.Ref
	for r := range m {
		out = append(out, r)
	}
	sortRefs(out)
	return out
}

var _ = Describe("metagraph", func() {
	// A catalog resource that is exactly the collected copy of a resource its
	// host's staged record matched is not stored as a row, nor are its edges; the
	// record stores the edges every such resource has once, and says it stands
	// for its members.
	It("Collected Copies Elided", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ka, kb := res(t, "Sshkey", "a", true, `{"key":"A"}`), res(t, "Sshkey", "b", true, `{"key":"B"}`)
		replaceCat(t, s, catalog("a", t0, []wire.Resource{ka}, nil))
		replaceCat(t, s, catalog("b", t0, []wire.Resource{kb}, nil))
		before := rowCount(t, s)

		ca, _ := collectedCopy(t, ka)
		cb, _ := collectedCopy(t, kb)
		c := collectorCatalog("c", t0, nil, ca, cb)
		replaceRecs(t, s, c, []CollectionRecord{matched(t, "c", "Sshkey", ka, kb)})

		rs, es := storedCatalog(t, s, "c")
		Expect(rs).To(HaveLen(2), "c's rows = %v, want Class[main] and File[/x] only", refStrings(sortedRefKeys(rs)))
		Expect(rs[wire.Ref{Type: "File", Title: "/x"}].Type).NotTo(BeEquivalentTo(""), "c's rows = %v, want Class[main] and File[/x] only", refStrings(sortedRefKeys(rs)))
		want := map[wire.Edge]bool{edge(wire.Ref{Type: "Class", Title: "main"}, wire.Ref{Type: "File", Title: "/x"}, "contains"): true}
		Expect(es).To(Equal(want), "c's edges = %v, want %v", es, want)
		got := rowCount(t, s)
		Expect(got).To(BeEquivalentTo(before+2), "rows %d, want %d", got, before+2)
		recs := collectionsOf(t, s, "c")
		Expect(recs).To(HaveLen(1), "c's record = %+v, want it to materialise with edges %+v", recs, memberEdgesWant)
		Expect(recs[0].Materialises).To(BeTrue(), "c's record = %+v, want it to materialise with edges %+v", recs, memberEdgesWant)
		Expect(recs[0].MemberEdges).To(Equal(memberEdgesWant), "c's record = %+v, want it to materialise with edges %+v", recs, memberEdgesWant)
		Expect(recs[0].Matched).To(BeNil(), "c's record = %+v, want it to materialise with edges %+v", recs, memberEdgesWant)
	})

	// No staged record, a collector override, a local resource of the same type
	// and title, and a ref two exporters' copies disagree on are all stored as
	// ordinary rows.
	DescribeTable("Not Elided Without Exact Match",
		func(build func(t testing.TB) (wire.Resource, []CollectionRecord)) {
			t := GinkgoTB()
			res, recs := build(t)
			s := openTest(t, t.TempDir())
			c := collectorCatalog("c", t0, nil, res)
			replaceRecs(t, s, c, recs)
			assertStored(t, s, c)
			for _, r := range collectionsOf(t, s, "c") {
				Expect(r.Materialises).To(BeFalse(), "record %+v materialises with nothing elided", r)
				Expect(r.MemberEdges).To(BeNil(), "record %+v materialises with nothing elided", r)
			}
		},
		Entry("no staged record", func(t testing.TB) (wire.Resource, []CollectionRecord) {
			ca, _ := collectedCopy(t, res(t, "Sshkey", "a", true, `{"key":"A"}`))
			return ca, nil
		}),
		Entry("staged record without a matched set", func(t testing.TB) (wire.Resource, []CollectionRecord) {
			ca, _ := collectedCopy(t, res(t, "Sshkey", "a", true, `{"key":"A"}`))
			return ca, []CollectionRecord{rec("c", "Sshkey", "", dg("x"))}
		}),
		Entry("record of another type", func(t testing.TB) (wire.Resource, []CollectionRecord) {
			ca, _ := collectedCopy(t, res(t, "Sshkey", "a", true, `{"key":"A"}`))
			return ca, []CollectionRecord{matched(t, "c", "File", wire.Resource{Type: "File", Title: "a"})}
		}),
		Entry("override", func(t testing.TB) (wire.Resource, []CollectionRecord) {
			ka := res(t, "Sshkey", "a", true, `{"key":"A"}`)
			override, _ := collectedCopy(t, ka)
			override.Parameters = mustParams(map[string]any{"key": "A", "target": "/etc/ssh/known"})
			return override, []CollectionRecord{matched(t, "c", "Sshkey", ka)}
		}),
		Entry("local resource, same type and title", func(t testing.TB) (wire.Resource, []CollectionRecord) {
			ka := res(t, "Sshkey", "a", true, `{"key":"A"}`)
			return res(t, "Sshkey", "a", false, `{"key":"A"}`), []CollectionRecord{matched(t, "c", "Sshkey", ka)}
		}),
		Entry("exporters disagree", func(t testing.TB) (wire.Resource, []CollectionRecord) {
			ka := res(t, "Sshkey", "a", true, `{"key":"A"}`)
			ca, _ := collectedCopy(t, ka)
			ambiguous := matched(t, "c", "Sshkey", ka)
			ambiguous.Matched[ka.Ref()] = ""
			return ca, []CollectionRecord{ambiguous}
		}),
	)

	// Copies whose edges differ from the rest of their record's (here one also
	// notifies File[/y]) are stored as rows, and so is any copy with an edge to
	// another copy; the record keeps the edges most of its copies share.
	It("Elided Only With The Records Edges", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		var exports, copies []wire.Resource
		for _, title := range []string{"a", "b", "c", "d", "e"} {
			e := res(t, "Sshkey", title, true, `{}`)
			cp, _ := collectedCopy(t, e)
			exports, copies = append(exports, e), append(copies, cp)
		}
		y := wire.Resource{Type: "File", Title: "/y", Tags: []string{"file"}, File: "/site.pp", Line: 2}
		c := collectorCatalog("h", t0, []wire.Resource{y}, copies...)
		c.Edges = append(c.Edges,
			edge(copies[2].Ref(), y.Ref(), "notifies"),
			edge(copies[3].Ref(), copies[4].Ref(), "before"))
		replaceRecs(t, s, c, []CollectionRecord{matched(t, "h", "Sshkey", exports...)})

		rs, es := storedCatalog(t, s, "h")
		var stored []string
		for ref := range rs {
			if ref.Type == "Sshkey" {
				stored = append(stored, ref.Title)
			}
		}
		slices.Sort(stored)
		sameStrings(t, "stored Sshkeys", stored, []string{"c", "d", "e"})
		for e := range es {
			Expect(e.Source.Title).NotTo(BeEquivalentTo("a"), "edge %v of an elided copy stored", e)
			Expect(e.Source.Title).NotTo(BeEquivalentTo("b"), "edge %v of an elided copy stored", e)
			Expect(e.Target.Title).NotTo(BeEquivalentTo("a"), "edge %v of an elided copy stored", e)
			Expect(e.Target.Title).NotTo(BeEquivalentTo("b"), "edge %v of an elided copy stored", e)
		}
		for _, e := range c.Edges {
			touchesElided := e.Source.Type == "Sshkey" && (e.Source.Title == "a" || e.Source.Title == "b") ||
				e.Target.Type == "Sshkey" && (e.Target.Title == "a" || e.Target.Title == "b")
			Expect(!touchesElided && !es[e]).To(BeFalse(), "edge %v not stored", e)
		}
		recs := collectionsOf(t, s, "h")
		Expect(recs).To(HaveLen(1), "record %+v", recs)
		Expect(recs[0].Materialises).To(BeTrue(), "record %+v", recs)
		Expect(recs[0].MemberEdges).To(Equal(memberEdgesWant), "record %+v", recs)
	})

	// Two groups of one size: the lowest encoding of the edges wins, here the
	// shorter list, every time, so an unchanged catalog stays unchanged.
	It("Breaks A Tie Between Edge Groups By Their Encoding", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		var exports, copies []wire.Resource
		for _, title := range []string{"a", "b", "c", "d"} {
			e := res(t, "Sshkey", title, true, `{}`)
			cp, _ := collectedCopy(t, e)
			exports, copies = append(exports, e), append(copies, cp)
		}
		y := wire.Resource{Type: "File", Title: "/y", Tags: []string{"file"}, File: "/site.pp", Line: 2}
		at := func(m int) wire.Catalog {
			c := collectorCatalog("h", t0.Add(time.Duration(m)*time.Minute), []wire.Resource{y}, copies...)
			c.Edges = append(c.Edges, edge(copies[2].Ref(), y.Ref(), "notifies"), edge(copies[3].Ref(), y.Ref(), "notifies"))
			return c
		}
		recs := func() []CollectionRecord { return []CollectionRecord{matched(t, "h", "Sshkey", exports...)} }

		replaceRecs(t, s, at(0), recs())
		rs, _ := storedCatalog(t, s, "h")
		var stored []string
		for ref := range rs {
			if ref.Type == "Sshkey" {
				stored = append(stored, ref.Title)
			}
		}
		slices.Sort(stored)
		sameStrings(t, "stored Sshkeys", stored, []string{"c", "d"})
		got := collectionsOf(t, s, "h")
		Expect(got).To(HaveLen(1))
		Expect(got[0].MemberEdges).To(Equal(memberEdgesWant))
		// The groups come from a map, so one plan could be right by chance.
		for m := 1; m <= 32; m++ {
			Expect(replaceRecs(t, s, at(m), recs()).Unchanged).To(BeTrue(), "submission %d", m)
		}
	})

	// The same catalog is unchanged only while the staged records elide the same
	// resources. When the records stop matching (they timed out, so none were
	// staged), the copies come back as rows; when they match again, the rows go.
	It("Elision Follows The Records", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ka := res(t, "Sshkey", "a", true, `{}`)
		replaceCat(t, s, catalog("a", t0, []wire.Resource{ka}, nil))
		ca, _ := collectedCopy(t, ka)
		recs := func() []CollectionRecord { return []CollectionRecord{matched(t, "c", "Sshkey", ka)} }
		at := func(m int) wire.Catalog { return collectorCatalog("c", t0.Add(time.Duration(m)*time.Minute), nil, ca) }

		replaceRecs(t, s, at(0), recs())
		elided := rowCount(t, s)
		r2 := replaceRecs(t, s, at(1), recs())
		Expect(r2.Unchanged).To(BeTrue(), "same catalog, same records: not unchanged")
		r3 := replaceRecs(t, s, at(2), []CollectionRecord{})
		Expect(r3.Unchanged).To(BeFalse(), "same catalog, records gone: unchanged, so the copy stays elided with nothing standing for it")
		assertStored(t, s, at(2))
		got2 := rowCount(t, s)
		Expect(got2).To(BeEquivalentTo(elided+1), "rows %d, want %d", got2, elided+1)
		r := replaceRecs(t, s, at(3), recs())
		Expect(r.Unchanged).To(BeFalse(), "records back: unchanged")
		got := rowCount(t, s)
		Expect(got).To(BeEquivalentTo(elided), "rows %d after eliding again, want %d", got, elided)
	})

	// Once the elision plan is made, a prepared catalog keeps no matched set
	// (each may hold thousands of refs), whether or not its records elide
	// anything.
	It("Prepared Catalog Drops Matched Sets", func() {
		t := GinkgoTB()
		ka, kb := res(t, "Sshkey", "a", true, `{"key":"A"}`), res(t, "Sshkey", "b", true, `{"key":"B"}`)
		ca, _ := collectedCopy(t, ka)
		for name, c := range map[string]wire.Catalog{
			"eliding":     collectorCatalog("c", t0, nil, ca),
			"not eliding": collectorCatalog("c", t0, nil),
		} {
			p, err := prepareCatalog(c, []CollectionRecord{matched(t, "c", "Sshkey", ka, kb), matched(t, "c", "File", kb)}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(p.collections).To(HaveLen(2), "%s: %d records prepared, want 2", name, len(p.collections))
			for _, r := range p.collections {
				Expect(r.Matched).To(BeNil(), "%s: prepared record %s %q keeps its matched set (%d refs)", name, r.Type, r.Filter, len(r.Matched))
			}
		}
	})
})

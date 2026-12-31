package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

func rec(certname, typ, filter, digest string) CollectionRecord {
	return CollectionRecord{Certname: certname, Type: typ, Filter: filter, Digest: digest, At: t0}
}

// dg is a stand-in collection digest named label: the hex sha256 of label,
// the form collect.View.Collect gives.
func dg(label string) string {
	sum := sha256.Sum256([]byte(label))
	return hex.EncodeToString(sum[:])
}

func replaceWith(t testing.TB, s *Store, minute int, recs []CollectionRecord) CatalogResult {
	t.Helper()
	c := catalog("a", t0.Add(time.Duration(minute)*time.Minute), nil, nil)
	r, err := s.ReplaceCatalog(context.Background(), soon(), c, recs, nil)
	Expect(err).NotTo(HaveOccurred())
	return r
}

func collectionsOf(t testing.TB, s *Store, certname string) []CollectionRecord {
	t.Helper()
	got, err := s.Collections(context.Background(), certname)
	Expect(err).NotTo(HaveOccurred())
	return got
}

var _ = Describe("collections", func() {
	It("Records Replaced Not Appended", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replaceWith(t, s, 0, []CollectionRecord{rec("a", "Sshkey", "f1", dg("d1")), rec("a", "File", "f2", dg("d2"))})
		got := collectionsOf(t, s, "a")
		want := []CollectionRecord{rec("a", "File", "f2", dg("d2")), rec("a", "Sshkey", "f1", dg("d1"))}
		Expect(got).To(Equal(want), "got %+v, want %+v", got, want)

		// Same catalog content (unchanged) still swaps the records.
		r := replaceWith(t, s, 1, []CollectionRecord{rec("a", "Sshkey", "f1", dg("d9"))})
		Expect(r.Unchanged).To(BeTrue(), "setup: catalog was expected to be unchanged")
		got = collectionsOf(t, s, "a")
		Expect(got).To(HaveLen(1), "after swap got %+v, want one Sshkey d9", got)
		Expect(got[0].Digest).To(BeEquivalentTo(dg("d9")), "after swap got %+v, want one Sshkey d9", got)

		// No queries in the compile clears the host's records, for nil and empty.
		replaceWith(t, s, 2, nil)
		got2 := collectionsOf(t, s, "a")
		Expect(got2).To(BeEmpty(), "nil left %+v", got2)
		replaceWith(t, s, 3, []CollectionRecord{rec("a", "Sshkey", "f1", dg("d1"))})
		replaceWith(t, s, 4, []CollectionRecord{})
		got3 := collectionsOf(t, s, "a")
		Expect(got3).To(BeEmpty(), "empty left %+v", got3)
	})

	It("Duplicate Records Deduped", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replaceWith(t, s, 0, []CollectionRecord{rec("a", "Sshkey", "f", dg("first")), rec("a", "Sshkey", "f", dg("second"))})
		got := collectionsOf(t, s, "a")
		Expect(got).To(HaveLen(1), "got %+v, want one row, last digest", got)
		Expect(got[0].Digest).To(BeEquivalentTo(dg("second")), "got %+v, want one row, last digest", got)
	})

	It("Older Catalog Keeps Records", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replaceWith(t, s, 5, []CollectionRecord{rec("a", "Sshkey", "f", dg("new"))})
		r := replaceWith(t, s, 1, nil)
		Expect(r.Applied).To(BeFalse(), "older catalog applied")
		got := collectionsOf(t, s, "a")
		Expect(got).To(HaveLen(1), "older catalog changed records: %+v", got)
		Expect(got[0].Digest).To(BeEquivalentTo(dg("new")), "older catalog changed records: %+v", got)
	})

	It("Collectors Of And Isolation", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		for _, h := range []string{"b", "a"} {
			c := catalog(h, t0, nil, nil)
			_, err2 := s.ReplaceCatalog(context.Background(), soon(), c,
				[]CollectionRecord{rec(h, "Sshkey", "f", dg("d-"+h)), rec(h, "File", "f", dg("x"))}, nil)
			Expect(err2).NotTo(HaveOccurred())
		}
		got, err := s.CollectorsOf(context.Background(), "Sshkey")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(2), "CollectorsOf = %+v", got)
		Expect(got[0].Certname).To(BeEquivalentTo("a"), "CollectorsOf = %+v", got)
		Expect(got[1].Certname).To(BeEquivalentTo("b"), "CollectorsOf = %+v", got)
		Expect(got[0].Digest).To(BeEquivalentTo(dg("d-a")), "CollectorsOf = %+v", got)
		none, err2 := s.CollectorsOf(context.Background(), "Nope")
		Expect(err2).NotTo(HaveOccurred(), "unknown type = %+v, %v", none, err2)
		Expect(none).To(BeEmpty(), "unknown type = %+v, %v", none, err2)
		// A deactivated host no longer compiles, so its records do not count.
		deactivate(t, s, "a", t0.Add(time.Hour))
		got2, err3 := s.CollectorsOf(context.Background(), "Sshkey")
		Expect(err3).NotTo(HaveOccurred(), "CollectorsOf after deactivating a = %+v, %v", got2, err3)
		Expect(got2).To(HaveLen(1), "CollectorsOf after deactivating a = %+v, %v", got2, err3)
		Expect(got2[0].Certname).To(BeEquivalentTo("b"), "CollectorsOf after deactivating a = %+v, %v", got2, err3)
	})

	// The text of a collection query is the client's, and up to a megabyte.
	It("Errors Quote Long Text Clipped", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		long := strings.Repeat("x", 100_000)
		const most = 8 << 10
		_, err := s.ReplaceCatalog(context.Background(), soon(), catalog("a", t0, nil, nil),
			[]CollectionRecord{rec("a", long, long, "not a digest")}, nil)
		Expect(err).To(MatchError(And(ContainSubstring("collection of"), ContainSubstring("not a hex sha256"))))
		Expect(len(err.Error())).To(BeNumerically("<", most), "a bad digest")

		for _, col := range []string{`["` + long, `[["` + long + `"]]`} {
			replaceWith(t, s, 0, []CollectionRecord{rec("a", long, long, dg("d"))})
			_, err = s.write.Exec(`UPDATE collections SET member_edges = ?`, col)
			Expect(err).NotTo(HaveOccurred())
			_, err = s.Collections(context.Background(), "a")
			Expect(err).To(MatchError(ContainSubstring("member_edges")))
			Expect(len(err.Error())).To(BeNumerically("<", most), "damaged member edges")
		}
	})

	DescribeTable("refuses a damaged member edge",
		func(row string) {
			_, err := decodeMemberEdges(`[` + row + `]`)
			Expect(err).To(MatchError(ContainSubstring("malformed edge")))
		},
		Entry("an end that is neither source nor target", `["before","sorce","File","/x"]`),
		Entry("no relationship", `["","source","File","/x"]`),
		Entry("no type", `["before","source","","/x"]`),
		Entry("no title", `["before","source","File",""]`),
	)

	It("Purge Removes Collections", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx := context.Background()
		replaceWith(t, s, 0, []CollectionRecord{rec("a", "Sshkey", "f1", dg("d1"))})
		_, err2 := s.ReplaceCatalog(ctx, soon(), catalog("b", t0, nil, nil), []CollectionRecord{rec("b", "File", "f2", dg("d2"))}, nil)
		Expect(err2).NotTo(HaveOccurred())
		deactivate(t, s, "a", t0.Add(time.Hour))
		Expect(s.Purge(ctx, testenv.Patience, t0.Add(30*24*time.Hour), 14*24*time.Hour, nil)).To(Succeed())
		var n int
		Expect(s.read.QueryRow(`SELECT count(*) FROM collections WHERE certname = 'a'`).Scan(&n)).To(Succeed())
		Expect(n).To(BeEquivalentTo(0), "purged host left %d collections rows", n)
		got := collectionsOf(t, s, "b")
		Expect(got).To(HaveLen(1), "other host's records = %+v, want its one record", got)
	})
})

package store

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// preparedBuilt reports whether p holds the rows to write (want, wantEdges)
// rather than leaving them to ApplyCatalog.
func preparedBuilt(p PreparedCatalog) bool { return p.pending == nil }

func prepareFor(t testing.TB, s *Store, c wire.Catalog, recs []CollectionRecord) PreparedCatalog {
	t.Helper()
	p, err := s.PrepareCatalog(c, recs)
	Expect(err).NotTo(HaveOccurred())
	return p
}

var _ = Describe("prepare against the stored digest", func() {
	var (
		s *Store
		a wire.Resource
		b wire.Resource
		c wire.Catalog
	)
	BeforeEach(func() {
		t := GinkgoTB()
		s = openTest(t, t.TempDir())
		a = res(t, "File", "/a", false, `{"ensure":"file"}`)
		b = res(t, "Service", "b", true, `{"ensure":"running"}`)
		c = catalog("web", t0, []wire.Resource{a, b}, []wire.Edge{edge(a.Ref(), b.Ref(), "before")})
	})

	It("builds the rows for a host the store has not stored", func() {
		Expect(preparedBuilt(prepareFor(GinkgoTB(), s, c, nil))).To(BeTrue())
	})

	It("leaves the rows unbuilt for a catalog equal to the stored one, and applies it as unchanged", func() {
		t := GinkgoTB()
		replaceCat(t, s, c)
		again := c
		again.ProducerTimestamp = t0.Add(time.Minute)
		p := prepareFor(GinkgoTB(), s, again, nil)
		Expect(preparedBuilt(p)).To(BeFalse())
		Expect(p.want).To(BeNil())
		Expect(p.wantEdges).To(BeNil())
		got, err := s.ApplyCatalog(context.Background(), soon(), p, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Applied).To(BeTrue())
		Expect(got.Unchanged).To(BeTrue())
		assertStored(t, s, c)
	})

	It("keeps the size of the bodies to store when it leaves them unbuilt", func() {
		replaceCat(GinkgoTB(), s, c)
		built, err := prepareCatalog(c, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(prepareFor(GinkgoTB(), s, c, nil).size).To(Equal(built.size))
	})

	It("builds the rows once the catalog differs from the stored one", func() {
		t := GinkgoTB()
		replaceCat(t, s, c)
		changed := c
		changed.ProducerTimestamp = t0.Add(time.Minute)
		changed.Resources = []wire.Resource{a, res(t, "Service", "b", true, `{"ensure":"stopped"}`)}
		p := prepareFor(GinkgoTB(), s, changed, nil)
		Expect(preparedBuilt(p)).To(BeTrue())
		got, err := s.ApplyCatalog(context.Background(), soon(), p, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Unchanged).To(BeFalse())
		Expect(got.Changed).To(Equal([]wire.Ref{b.Ref()}))
		assertStored(t, s, changed)
	})

	It("builds the rows when only the elision plan differs", func() {
		t := GinkgoTB()
		ka := res(t, "Sshkey", "a", true, `{"key":"A"}`)
		ca, _ := collectedCopy(t, ka)
		cc := collectorCatalog("c", t0, nil, ca)
		replaceRecs(t, s, cc, nil)
		next := cc
		next.ProducerTimestamp = t0.Add(time.Minute)
		p := prepareFor(GinkgoTB(), s, next, []CollectionRecord{matched(t, "c", "Sshkey", ka)})
		Expect(preparedBuilt(p)).To(BeTrue())
	})

	It("stores the staged collections of a catalog it leaves unbuilt", func() {
		t := GinkgoTB()
		replaceCat(t, s, c)
		again := c
		again.ProducerTimestamp = t0.Add(time.Minute)
		recs := []CollectionRecord{rec("web", "Sshkey", "f1", dg("d1"))}
		p := prepareFor(GinkgoTB(), s, again, recs)
		Expect(preparedBuilt(p)).To(BeFalse())
		_, err := s.ApplyCatalog(context.Background(), soon(), p, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(collectionsOf(t, s, "web")).To(Equal(recs))
	})

	It("does not retain the elided resources or their edges while it waits", func() {
		t := GinkgoTB()
		ka, kb := res(t, "Sshkey", "a", true, `{"key":"A"}`), res(t, "Sshkey", "b", true, `{"key":"B"}`)
		ca, _ := collectedCopy(t, ka)
		cb, _ := collectedCopy(t, kb)
		cc := collectorCatalog("c", t0, nil, ca, cb)
		recs := []CollectionRecord{matched(t, "c", "Sshkey", ka, kb)}
		replaceRecs(t, s, cc, recs)
		full, err := prepareCatalog(cc, recs, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(full.want).To(HaveLen(2), "Class main and File /x are stored, the copies elided")
		next := cc
		next.ProducerTimestamp = t0.Add(time.Minute)
		p := prepareFor(GinkgoTB(), s, next, recs)
		Expect(preparedBuilt(p)).To(BeFalse())
		Expect(p.c.Resources).To(HaveLen(len(full.want)))
		Expect(p.c.Edges).To(HaveLen(len(full.wantEdges)))
		Expect(p.pending.sums).To(HaveLen(len(full.want)))
		Expect(p.size).To(Equal(full.size))
		got, err := s.ApplyCatalog(context.Background(), soon(), p, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Unchanged).To(BeTrue())
	})

	Describe("when the stored catalog changes between prepare and apply", func() {
		It("writes the whole catalog when another catalog for the host was applied first", func() {
			t := GinkgoTB()
			replaceCat(t, s, c)
			again := c
			again.ProducerTimestamp = t0.Add(2 * time.Minute)
			p := prepareFor(GinkgoTB(), s, again, nil)
			Expect(preparedBuilt(p)).To(BeFalse())

			other := catalog("web", t0.Add(time.Minute), []wire.Resource{res(t, "File", "/other", false, `{}`)}, nil)
			replaceCat(t, s, other)
			got, err := s.ApplyCatalog(context.Background(), soon(), p, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Applied).To(BeTrue())
			Expect(got.Unchanged).To(BeFalse())
			Expect(got.Added).To(ConsistOf(a.Ref(), b.Ref()))
			Expect(got.Removed).To(ConsistOf(wire.Ref{Type: "File", Title: "/other"}))
			assertStored(t, s, c)
		})

		It("builds only the stored rows of an eliding catalog from what it kept", func() {
			t := GinkgoTB()
			ka := res(t, "Sshkey", "a", true, `{"key":"A"}`)
			ca, _ := collectedCopy(t, ka)
			cc := collectorCatalog("c", t0, nil, ca)
			recs := []CollectionRecord{matched(t, "c", "Sshkey", ka)}
			replaceRecs(t, s, cc, recs)
			next := cc
			next.ProducerTimestamp = t0.Add(2 * time.Minute)
			p := prepareFor(GinkgoTB(), s, next, recs)
			Expect(preparedBuilt(p)).To(BeFalse())

			other := catalog("c", t0.Add(time.Minute), []wire.Resource{res(t, "File", "/other", false, `{}`)}, nil)
			replaceCat(t, s, other)
			got, err := s.ApplyCatalog(context.Background(), soon(), p, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Unchanged).To(BeFalse())
			Expect(got.Added).To(ConsistOf(wire.Ref{Type: "Class", Title: "main"}, wire.Ref{Type: "File", Title: "/x"}))
			Expect(rowCount(t, s)).To(BeEquivalentTo(2))
		})

		It("writes the whole catalog when the host was purged first", func() {
			t := GinkgoTB()
			replaceCat(t, s, c)
			again := c
			again.ProducerTimestamp = t0.Add(time.Minute)
			p := prepareFor(GinkgoTB(), s, again, nil)
			Expect(preparedBuilt(p)).To(BeFalse())

			deactivate(t, s, "web", t0.Add(30*time.Second))
			_, purged := expireAndPurge(t, s, t0.Add(30*24*time.Hour))
			Expect(purged).To(Equal([]string{"web"}))
			got, err := s.ApplyCatalog(context.Background(), soon(), p, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Applied).To(BeTrue())
			Expect(got.Unchanged).To(BeFalse())
			Expect(got.Added).To(ConsistOf(a.Ref(), b.Ref()))
			Expect(got.Exports.Upserts).To(HaveLen(1))
			assertStored(t, s, c)
		})

		It("prepares a purged host's catalog in full", func() {
			t := GinkgoTB()
			replaceCat(t, s, c)
			deactivate(t, s, "web", t0.Add(30*time.Second))
			expireAndPurge(t, s, t0.Add(30*24*time.Hour))
			Expect(preparedBuilt(prepareFor(GinkgoTB(), s, c, nil))).To(BeTrue())
		})

		It("restores the exports of a host the catalog reactivates", func() {
			t := GinkgoTB()
			replaceCat(t, s, c)
			deactivate(t, s, "web", t0.Add(time.Minute))
			again := c
			again.ProducerTimestamp = t0.Add(2 * time.Minute)
			p := prepareFor(GinkgoTB(), s, again, nil)
			Expect(preparedBuilt(p)).To(BeFalse())
			got, err := s.ApplyCatalog(context.Background(), soon(), p, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Unchanged).To(BeTrue())
			Expect(got.Exports.Upserts).To(HaveLen(1))
			Expect(got.Exports.Upserts[0].Ref()).To(Equal(b.Ref()))
		})

		It("does not apply a catalog older than the stored one", func() {
			t := GinkgoTB()
			replaceCat(t, s, c)
			older := c
			older.ProducerTimestamp = t0.Add(-time.Minute)
			p := prepareFor(GinkgoTB(), s, older, nil)
			got, err := s.ApplyCatalog(context.Background(), soon(), p, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Applied).To(BeFalse())
			assertStored(t, s, c)
		})
	})
})

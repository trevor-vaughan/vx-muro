package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// knownCatalog is a host's catalog of two resources joined by an edge,
// the same for every host, so hosts share its bodies and refs.
func knownCatalog(t testing.TB, certname string, ts time.Time) wire.Catalog {
	a := res(t, "File", "/etc/shared", false, `{"ensure":"file"}`)
	b := res(t, "Service", "shared", false, `{"ensure":"running"}`)
	return catalog(certname, ts, []wire.Resource{a, b}, []wire.Edge{edge(a.Ref(), b.Ref(), "before")})
}

var _ = Describe("known", func() {
	// Checks that bodies and refs the writer has seen, then purge deleted, are
	// written again for the next host that has them: the writer must not take
	// them as still stored.
	It("Known Rows Forgotten On Purge", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replaceCat(t, s, knownCatalog(t, "a", t0))
		deactivate(t, s, "a", t0.Add(time.Minute))
		_, purged2 := expireAndPurge(t, s, t0.Add(30*24*time.Hour))
		Expect(purged2).To(HaveLen(1), "purged %v, want [a]", purged2)
		var bodies, refs int
		Expect(s.read.QueryRow(`SELECT (SELECT count(*) FROM bodies), (SELECT count(*) FROM refs)`).Scan(&bodies, &refs)).To(Succeed())
		Expect(bodies).To(BeEquivalentTo(0), "after purge: %d bodies, %d refs, want none", bodies, refs)
		Expect(refs).To(BeEquivalentTo(0), "after purge: %d bodies, %d refs, want none", bodies, refs)
		b := knownCatalog(t, "b", t0.Add(2*time.Minute))
		replaceCat(t, s, b)
		assertStored(t, s, b)
	})

	// Checks that bodies and refs written by a transaction that rolled back are
	// written again by the next one.
	It("Known Rows Forgotten On Rollback", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		p, err := prepareCatalog(knownCatalog(t, "a", t0), nil, nil)
		Expect(err).NotTo(HaveOccurred())
		boom := errors.New("boom")
		err = s.submitCommand(context.Background(), soon(), 1, func(ctx context.Context, tx *sql.Tx) (func(), error) {
			var hostID int64
			if err := tx.QueryRowContext(ctx, `INSERT INTO hosts (certname, last_seen) VALUES ('a', 0) RETURNING id`).Scan(&hostID); err != nil {
				return nil, err
			}
			if err := writeResources(ctx, tx, hostID, nil, p.want, &CatalogResult{}, s.known, s.holders); err != nil {
				return nil, err
			}
			if err := writeEdges(ctx, tx, hostID, p.wantEdges, s.known); err != nil {
				return nil, err
			}
			return nil, boom
		})
		Expect(err).To(MatchError(boom), "err = %v, want boom", err)
		b := knownCatalog(t, "b", t0)
		replaceCat(t, s, b)
		assertStored(t, s, b)
	})

	// Checks that what the writer remembers stops growing at knownBytes, however
	// long the refs' titles are.
	It("Known Rows Bounded In Bytes", func() {
		t := GinkgoTB()
		old := knownBytes
		knownBytes = 10 << 10
		t.Cleanup(func() { knownBytes = old })
		k := newKnownRows()
		long := strings.Repeat("t", 1000)
		for i := range 100 {
			k.sawRef(wire.Ref{Type: "File", Title: fmt.Sprintf("%s%d", long, i)}, int64(i))
			k.sawBody(bytes.Repeat([]byte{byte(i)}, 32), int64(i))
		}
		k.commit()
		Expect(k.bytes).To(BeNumerically("<=", knownBytes), "remembers %d bytes, over the %d bound", k.bytes, knownBytes)
		Expect(k.refs).NotTo(BeEmpty(), "remembers %d of 100 refs, want some but not all", len(k.refs))
		Expect(len(k.refs)).To(BeNumerically("<", 100), "remembers %d of 100 refs, want some but not all", len(k.refs))
		k.forget()
		Expect(k.bytes).To(BeEquivalentTo(0), "after forget: %d bytes, %d refs, %d bodies", k.bytes, len(k.refs), len(k.bodies))
		Expect(k.refs).To(BeEmpty(), "after forget: %d bytes, %d refs, %d bodies", k.bytes, len(k.refs), len(k.bodies))
		Expect(k.bodies).To(BeEmpty(), "after forget: %d bytes, %d refs, %d bodies", k.bytes, len(k.refs), len(k.bodies))
	})
})

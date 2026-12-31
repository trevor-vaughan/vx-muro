package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"sort"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

func deactivate(t testing.TB, s *Store, certname string, ts time.Time) (called []string) {
	t.Helper()
	_, err := s.Deactivate(context.Background(), soon(), wire.Deactivate{Certname: certname, ProducerTimestamp: ts},
		func(c string) { called = append(called, c) })
	Expect(err).NotTo(HaveOccurred(), "Deactivate: %v", err)
	return called
}

// expireAndPurge runs a lifecycle sweep as the server does: Expire, then Purge.
func expireAndPurge(t testing.TB, s *Store, now time.Time) (expired, purged []string) {
	t.Helper()
	ctx := context.Background()
	calls := 0
	err2 := s.Expire(ctx, soon(), now, 7*24*time.Hour, func(e []string) { calls++; expired = e })
	Expect(err2).NotTo(HaveOccurred(), "Expire: %v", err2)
	Expect(calls).To(BeEquivalentTo(1), "Expire after called %d times", calls)
	err := s.Purge(ctx, testenv.Patience, now, 14*24*time.Hour, func(p []string) { purged = append(purged, p...) })
	Expect(err).NotTo(HaveOccurred(), "Purge: %v", err)
	return expired, purged
}

func status(t testing.TB, s *Store, certname string) (deactivated, expired sql.NullInt64) {
	t.Helper()
	err := s.read.QueryRow(`SELECT deactivated_at, expired_at FROM hosts WHERE certname = ?`, certname).
		Scan(&deactivated, &expired)
	Expect(err).NotTo(HaveOccurred())
	return
}

func exports(t testing.TB, s *Store) map[string]ExportDelta {
	t.Helper()
	m, err := s.Exports(context.Background())
	Expect(err).NotTo(HaveOccurred(), "Exports: %v", err)
	return m
}

func setLastSeen(t testing.TB, s *Store, certname string, at time.Time) {
	t.Helper()
	err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
		_, err := tx.Exec(`UPDATE hosts SET last_seen = ? WHERE certname = ?`, at.UnixMilli(), certname)
		return nil, err
	})
	Expect(err).NotTo(HaveOccurred())
}

var _ = Describe("lifecycle", func() {
	It("Reactivates", func() {
		null := sql.NullInt64{}
		at := func(ms int64) sql.NullInt64 { return sql.NullInt64{Int64: ms, Valid: true} }
		for _, tc := range []struct {
			name       string
			deact, exp sql.NullInt64
			want       bool
		}{
			{"active", null, null, false},
			{"deactivated before", at(5), null, true},
			{"deactivated at", at(10), null, false},
			{"deactivated after", at(15), null, false},
			{"expired before", null, at(5), true},
			{"expired after", null, at(15), false},
			{"both before", at(5), at(6), true},
			{"deactivated before, expired after", at(5), at(15), false},
			{"deactivated after, expired before", at(15), at(5), false},
			{"deactivated at, expired before", at(10), at(5), true},
		} {
			got := reactivates(tc.deact, tc.exp, 10)
			Expect(got).To(BeEquivalentTo(tc.want), "%s: reactivates = %v, want %v", tc.name, got, tc.want)
		}
	})

	It("Deactivate Then Newer Catalog Reactivates", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		exp := res(t, "Nagios_host", "h", true, `{}`)
		c := catalog("h", t0, []wire.Resource{exp, res(t, "File", "/x", false, `{}`)}, nil)
		replaceCat(t, s, c)
		_, ok2 := exports(t, s)["h"]
		Expect(ok2).To(BeTrue(), "active host missing from Exports")

		deactTS := t0.Add(time.Minute)
		got2 := deactivate(t, s, "h", deactTS)
		Expect(got2).To(Equal([]string{"h"}), "after called with %v", got2)
		d2, _ := status(t, s, "h")
		Expect(d2.Valid).To(BeTrue(), "deactivated_at = %v, want producer_timestamp %d", d2, deactTS.UnixMilli())
		Expect(d2.Int64).To(BeEquivalentTo(deactTS.UnixMilli()), "deactivated_at = %v, want producer_timestamp %d", d2, deactTS.UnixMilli())
		_, ok3 := exports(t, s)["h"]
		Expect(ok3).To(BeFalse(), "deactivated host still in Exports")

		// A catalog newer than the stored one but older than the deactivation is
		// stored without reactivating, and its exports stay out of the index.
		between := catalog("h", t0.Add(30*time.Second), []wire.Resource{exp, res(t, "File", "/y", false, `{}`)}, nil)
		got := replaceCat(t, s, between)
		Expect(got.Applied).To(BeTrue(), "catalog before deactivation: %+v, want applied with empty delta", got)
		Expect(len(got.Exports.Upserts)+len(got.Exports.Deletes)).To(BeEquivalentTo(0), "catalog before deactivation: %+v, want applied with empty delta", got)
		d3, _ := status(t, s, "h")
		Expect(d3.Valid).To(BeTrue(), "catalog older than the deactivation reactivated the host")

		// The same content again, produced after the deactivation: unchanged, but
		// the host is back and the index must see all of its exports again.
		again := catalog("h", t0.Add(2*time.Minute), between.Resources, nil)
		got = replaceCat(t, s, again)
		Expect(got.Unchanged).To(BeTrue(), "expected unchanged catalog, got %+v", got)
		d, e2 := status(t, s, "h")
		Expect(d.Valid).To(BeFalse(), "after newer catalog deactivated_at=%v expired_at=%v, want both cleared", d, e2)
		Expect(e2.Valid).To(BeFalse(), "after newer catalog deactivated_at=%v expired_at=%v, want both cleared", d, e2)
		sameStrings(t, "reactivation Upserts", resStrings(got.Exports.Upserts), []string{"Nagios_host[h]"})
		e3, ok4 := exports(t, s)["h"]
		Expect(ok4).To(BeTrue(), "reactivated host Exports = %+v", e3)
		Expect(e3.Upserts).To(HaveLen(1), "reactivated host Exports = %+v", e3)
	})

	It("Deactivate Stale", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replace(t, s, facts(t, "h", t0, `{}`))
		got2 := deactivate(t, s, "h", t0.Add(-time.Second))
		Expect(got2).To(BeEmpty(), "stale deactivate ran after for %v", got2)
		d2, _ := status(t, s, "h")
		Expect(d2.Valid).To(BeFalse(), "deactivate older than stored facts was applied")

		// A deactivation older than one already recorded does not move it back,
		// and a newer one moves it forward.
		deactivate(t, s, "h", t0.Add(2*time.Minute))
		got := deactivate(t, s, "h", t0.Add(time.Minute))
		Expect(got).To(BeEmpty(), "older deactivate ran after for %v", got)
		d, _ := status(t, s, "h")
		Expect(d.Int64).To(BeEquivalentTo(t0.Add(2*time.Minute).UnixMilli()), "deactivated_at = %d", d.Int64)
	})

	// Checks that deactivating a host vx-muro has never stored records it as
	// deactivated, as OpenVoxDB does, so a catalog produced before the
	// deactivation (delivered late) is stored without reactivating it, while a
	// newer one does reactivate it. The host is purged after node_purge_ttl like
	// any deactivated host.
	It("Deactivate Unknown Host Then Older Catalog", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		base := time.Now().Add(-time.Hour)
		deactTS := base.Add(time.Minute)
		got2 := deactivate(t, s, "ghost", deactTS)
		Expect(got2).To(Equal([]string{"ghost"}), "after called with %v, want [ghost]", got2)
		h, found, err := s.Host(context.Background(), "ghost")
		Expect(err).NotTo(HaveOccurred(), "Host(ghost) found=%v err=%v, want the deactivated row", found, err)
		Expect(found).To(BeTrue(), "Host(ghost) found=%v err=%v, want the deactivated row", found, err)
		Expect(h.DeactivatedAt.Equal(deactTS.Truncate(time.Millisecond))).To(BeTrue(), "deactivated unknown host row = %+v", h)
		Expect(h.ExpiredAt.IsZero()).To(BeTrue(), "deactivated unknown host row = %+v", h)
		Expect(h.FactsAt.IsZero()).To(BeTrue(), "deactivated unknown host row = %+v", h)
		Expect(h.CatalogAt.IsZero()).To(BeTrue(), "deactivated unknown host row = %+v", h)
		Expect(h.FactsEnvironment).To(BeEquivalentTo(""), "deactivated unknown host row = %+v", h)
		Expect(h.CatalogEnvironment).To(BeEquivalentTo(""), "deactivated unknown host row = %+v", h)
		got := deactivate(t, s, "ghost", base)
		Expect(got).To(BeEmpty(), "older deactivate of the recorded host ran after for %v", got)

		older := replaceCat(t, s, catalog("ghost", base, []wire.Resource{res(t, "Nagios_host", "ghost", true, `{}`)}, nil))
		Expect(older.Applied).To(BeTrue(), "older catalog: applied %v, export upserts %v", older.Applied, older.Exports.Upserts)
		Expect(older.Exports.Upserts).To(BeEmpty(), "older catalog: applied %v, export upserts %v", older.Applied, older.Exports.Upserts)
		d2, _ := status(t, s, "ghost")
		Expect(d2.Valid).To(BeTrue(), "older catalog moved deactivated_at to %v", d2)
		Expect(d2.Int64).To(BeEquivalentTo(deactTS.UnixMilli()), "older catalog moved deactivated_at to %v", d2)
		_, ok2 := exports(t, s)["ghost"]
		Expect(ok2).To(BeFalse(), "older catalog resurrected the deactivated host's exports")

		newer := replaceCat(t, s, catalog("ghost", base.Add(2*time.Minute), []wire.Resource{res(t, "Nagios_host", "ghost", true, `{}`)}, nil))
		d, _ := status(t, s, "ghost")
		Expect(d.Valid).To(BeFalse(), "newer catalog: deactivated_at %v, export upserts %v", d, newer.Exports.Upserts)
		Expect(newer.Exports.Upserts).To(HaveLen(1), "newer catalog: deactivated_at %v, export upserts %v", d, newer.Exports.Upserts)

		deactivate(t, s, "never-seen", base)
		_, purged := expireAndPurge(t, s, base.Add(15*24*time.Hour))
		Expect(purged).To(Equal([]string{"never-seen"}), "purged %v, want the deactivated unknown host", purged)
	})

	It("Expire And Purge", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		base := time.Now()
		day := 24 * time.Hour
		produced := base.Add(-30 * day)
		shared := res(t, "File", "/etc/motd", false, `{}`)
		orphan := res(t, "File", "/only-silent", true, `{}`)
		replaceCat(t, s, catalog("silent", produced, []wire.Resource{shared, orphan},
			[]wire.Edge{edge(shared.Ref(), orphan.Ref(), "before")}))
		replace(t, s, facts(t, "silent", produced, `{"a":1}`))
		replaceCat(t, s, catalog("live", produced, []wire.Resource{shared}, nil))
		replaceCat(t, s, catalog("gone", produced, []wire.Resource{res(t, "File", "/only-gone", false, `{}`)}, nil))

		// "gone" was deactivated 15 days before the first sweep.
		deactivate(t, s, "gone", base.Add(-7*day))

		now1 := base.Add(8 * day)
		setLastSeen(t, s, "live", now1.Add(-time.Hour))
		expired, purged := expireAndPurge(t, s, now1)
		Expect(expired).To(Equal([]string{"silent"}), "expired = %v, want [silent]", expired)
		Expect(purged).To(Equal([]string{"gone"}), "purged = %v, want [gone]", purged)
		_, e2 := status(t, s, "silent")
		Expect(e2.Valid).To(BeTrue(), "expired_at = %v, want %d", e2, now1.UnixMilli())
		Expect(e2.Int64).To(BeEquivalentTo(now1.UnixMilli()), "expired_at = %v, want %d", e2, now1.UnixMilli())
		_, ok2 := exports(t, s)["silent"]
		Expect(ok2).To(BeFalse(), "expired host still in Exports")

		// Already-expired hosts are not reported again.
		expired2, purged2 := expireAndPurge(t, s, now1)
		Expect(len(expired2)+len(purged2)).To(BeEquivalentTo(0), "second sweep expired=%v purged=%v", expired2, purged2)

		now2 := now1.Add(15 * day)
		setLastSeen(t, s, "live", now2.Add(-time.Hour))
		expired, purged = expireAndPurge(t, s, now2)
		Expect(expired).To(BeEmpty(), "expired=%v purged=%v, want [] [silent]", expired, purged)
		Expect(purged).To(Equal([]string{"silent"}), "expired=%v purged=%v, want [] [silent]", expired, purged)
		for table, query := range map[string]string{
			"hosts":          `SELECT count(*) FROM hosts WHERE certname IN ('silent','gone')`,
			"facts":          `SELECT count(*) FROM facts WHERE certname IN ('silent','gone')`,
			"host_resources": `SELECT count(*) FROM host_resources WHERE host_id NOT IN (SELECT id FROM hosts)`,
			"edges":          `SELECT count(*) FROM edges WHERE host_id NOT IN (SELECT id FROM hosts)`,
		} {
			var n int
			Expect(s.read.QueryRow(query).Scan(&n)).To(Succeed())
			Expect(n).To(BeEquivalentTo(0), "%s still has %d rows of purged hosts", table, n)
		}
		var bodies []string
		rows, err := s.read.Query(`SELECT r.title FROM bodies b JOIN refs r ON r.id = b.ref_id ORDER BY r.title`)
		Expect(err).NotTo(HaveOccurred())
		defer func() {
			Expect(rows.Close()).To(Succeed())
		}()
		for rows.Next() {
			var title string
			Expect(rows.Scan(&title)).To(Succeed())
			bodies = append(bodies, title)
		}
		Expect(rows.Err()).To(Succeed())
		Expect(bodies).To(Equal([]string{"/etc/motd"}), "bodies left = %v, want only the one live still uses", bodies)
		// silent's edge named both refs; live still has File[/etc/motd].
		refsLeft, err := s.readStrings(context.Background(), `SELECT type || '[' || title || ']' FROM refs ORDER BY 1`)
		Expect(err).NotTo(HaveOccurred())
		Expect(refsLeft).To(Equal([]string{"File[/etc/motd]"}), "refs left = %v, want only the one a live host's resource still names", refsLeft)
	})

	// Host ids are never reused: a purge and a new host's catalog can share
	// one group commit, and the holders index must never see an id stand for
	// two hosts.
	It("Purged Host Id Not Reused", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		now := time.Now()
		hostID := func(certname string) int64 {
			var id int64
			Expect(s.read.QueryRow(`SELECT id FROM hosts WHERE certname = ?`, certname).Scan(&id)).To(Succeed())
			return id
		}
		replaceCat(t, s, catalog("a", now, []wire.Resource{res(t, "File", "/a", false, `{}`)}, nil))
		replaceCat(t, s, catalog("b", now, []wire.Resource{res(t, "File", "/b", false, `{}`)}, nil))
		highest := hostID("b")
		Expect(highest).To(BeNumerically(">", hostID("a")))
		deactivate(t, s, "b", now.Add(time.Minute))
		Expect(s.Purge(context.Background(), testenv.Patience, now.Add(30*24*time.Hour), 14*24*time.Hour, nil)).To(Succeed())
		replaceCat(t, s, catalog("c", now, []wire.Resource{res(t, "File", "/c", false, `{}`)}, nil))
		Expect(hostID("c")).To(BeNumerically(">", highest), "a host created after the highest-id host was purged reused its id")
	})

	It("Newer Facts Clear Expired", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replaceCat(t, s, catalog("h", t0, []wire.Resource{res(t, "Nagios_host", "h", true, `{}`)}, nil))
		replace(t, s, facts(t, "h", t0, `{"v":1}`))
		expiredAt := time.Now().Add(8 * 24 * time.Hour)
		expireAndPurge(t, s, expiredAt)

		var deltas []ExportDelta
		collect := func(d ExportDelta) { deltas = append(deltas, d) }

		// Facts produced before the expiry are stored but do not reactivate.
		_, err2 := s.ReplaceFacts(context.Background(), soon(), facts(t, "h", expiredAt.Add(-time.Hour), `{"v":2}`), collect)
		Expect(err2).NotTo(HaveOccurred())
		_, e2 := status(t, s, "h")
		Expect(e2.Valid).To(BeTrue(), "facts older than the expiry reactivated the host")
		Expect(deltas).To(BeEmpty(), "no reactivation, but after got %+v", deltas)

		res, err := s.ReplaceFacts(context.Background(), soon(), facts(t, "h", expiredAt.Add(time.Hour), `{"v":3}`), collect)
		Expect(err).NotTo(HaveOccurred(), "ReplaceFacts res.Applied=%v err=%v", res.Applied, err)
		Expect(res.Applied).To(BeTrue(), "ReplaceFacts applied=%v err=%v", res.Applied, err)
		d, e3 := status(t, s, "h")
		Expect(d.Valid).To(BeFalse(), "deactivated_at=%v expired_at=%v, want both cleared", d, e3)
		Expect(e3.Valid).To(BeFalse(), "deactivated_at=%v expired_at=%v, want both cleared", d, e3)
		Expect(deltas).To(HaveLen(1), "reactivation deltas = %+v", deltas)
		Expect(deltas[0].Certname).To(BeEquivalentTo("h"), "reactivation deltas = %+v", deltas)
		Expect(deltas[0].Environment).To(BeEquivalentTo("production"), "reactivation deltas = %+v", deltas)
		sameStrings(t, "facts reactivation Upserts", resStrings(deltas[0].Upserts), []string{"Nagios_host[h]"})
		_, ok2 := exports(t, s)["h"]
		Expect(ok2).To(BeTrue(), "reactivated host missing from Exports")
	})

	It("Exports", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		a := res(t, "Nagios_host", "a", true, `{"x":1}`)
		b := res(t, "Sshkey", "a", true, `{}`)
		c1 := catalog("a", t0, []wire.Resource{a, b, res(t, "File", "/local", false, `{}`)}, nil)
		c1.Environment = "staging"
		replaceCat(t, s, c1)
		replaceCat(t, s, catalog("none", t0, []wire.Resource{res(t, "File", "/x", false, `{}`)}, nil))
		// "same" exports a resource identical to one of a's, so both share its
		// body; "off" is deactivated, so its export is not loaded.
		replaceCat(t, s, catalog("same", t0, []wire.Resource{b}, nil))
		replaceCat(t, s, catalog("off", t0, []wire.Resource{res(t, "Sshkey", "off", true, `{}`)}, nil))
		deactivate(t, s, "off", t0.Add(time.Hour))
		got := exports(t, s)
		Expect(got).To(HaveLen(2), "Exports hosts = %v, want a and same", got)
		same := got["same"]
		Expect(same.Environment).To(Equal("production"), "delta %+v", same)
		Expect(same.Deletes).To(BeEmpty(), "delta %+v", same)
		sameStrings(t, "Exports same", resStrings(same.Upserts), []string{"Sshkey[a]"})
		d := got["a"]
		Expect(d.Certname).To(BeEquivalentTo("a"), "delta %+v", d)
		Expect(d.Environment).To(BeEquivalentTo("staging"), "delta %+v", d)
		Expect(d.Deletes).To(BeEmpty(), "delta %+v", d)
		sameStrings(t, "Exports a", resStrings(d.Upserts), []string{"Nagios_host[a]", "Sshkey[a]"})
		for _, r := range d.Upserts {
			Expect(r.Ref() == a.Ref() && paramText(r.Parameters) != `{"x":1}`).To(BeFalse(), "parameters %s", paramText(r.Parameters))
		}
	})

	// Exports starts from exported bodies, so it must not load an export whose
	// host expired, whose host was purged, or whose body no host references any
	// more (left until a purge's body sweep).
	It("Exports Skips Expired Purged And Orphaned", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		now := time.Now()
		live := res(t, "Sshkey", "live", true, `{}`)
		replaceCat(t, s, catalog("live", now, []wire.Resource{live}, nil))
		replaceCat(t, s, catalog("exp", now, []wire.Resource{res(t, "Sshkey", "exp", true, `{}`)}, nil))
		replaceCat(t, s, catalog("gone", now, []wire.Resource{res(t, "Sshkey", "gone", true, `{}`)}, nil))
		// gone's export is dropped from its catalog: its body stays, referenced by
		// no host, until a purge sweeps bodies.
		replaceCat(t, s, catalog("gone", now.Add(time.Minute), []wire.Resource{res(t, "File", "/x", false, `{}`)}, nil))
		var orphans int
		err2 := s.read.QueryRow(`SELECT count(*) FROM bodies b WHERE b.exported = 1
AND NOT EXISTS (SELECT 1 FROM host_resources hr WHERE hr.body_id = b.id)`).Scan(&orphans)
		Expect(err2).NotTo(HaveOccurred())
		Expect(orphans).To(BeEquivalentTo(1), "%d orphaned exported bodies, want gone's one", orphans)
		setLastSeen(t, s, "exp", now.Add(-8*24*time.Hour))
		Expect(s.Expire(context.Background(), soon(), now, 7*24*time.Hour, nil)).To(Succeed())
		got2 := exports(t, s)
		Expect(got2).To(HaveLen(1), "Exports with exp expired and gone's body orphaned = %+v, want live's only", got2)
		Expect(got2["live"].Upserts).To(HaveLen(1), "Exports with exp expired and gone's body orphaned = %+v, want live's only", got2)

		// A purged exporter, whose body another host shares: the body stays and
		// the live host's export is still loaded, the purged host's is not.
		replaceCat(t, s, catalog("twin", now, []wire.Resource{live}, nil))
		deactivate(t, s, "twin", now.Add(time.Hour))
		Expect(s.Purge(context.Background(), testenv.Patience, now.Add(30*24*time.Hour), 14*24*time.Hour, nil)).To(Succeed())
		h, found2, err3 := s.Host(context.Background(), "twin")
		Expect(err3).NotTo(HaveOccurred(), "twin after purge: %+v found=%v err=%v", h, found2, err3)
		Expect(found2).To(BeFalse(), "twin after purge: %+v found=%v err=%v", h, found2, err3)
		got := exports(t, s)
		Expect(got).To(HaveLen(1), "Exports after purging twin = %+v, want live's only", got)
		sameStrings(t, "Exports live", resStrings(got["live"].Upserts), []string{"Sshkey[live]"})
	})

	// Pins that one host's exports seek by certname. Exports across hosts reads
	// no resource rows ("cross-host reads" in crosshost_test.go).
	It("Exports Query Plans", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		host := queryPlan(t, s, hostExportsQuery, "a")
		Expect(host).To(ContainSubstring("(certname=?)"), "one host's exports plan does not seek by certname:\n%s", host)
		Expect(host).NotTo(ContainSubstring("SCAN"), "one host's exports plan does not seek by certname:\n%s", host)
	})

	It("Purge In Batches", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		base := time.Now()
		for i := range 5 {
			h := fmt.Sprintf("h%d", i)
			replaceCat(t, s, catalog(h, base.Add(-30*24*time.Hour), []wire.Resource{
				res(t, "File", "/"+h+"/a", false, `{}`), res(t, "File", "/"+h+"/b", false, `{}`)}, nil))
			deactivate(t, s, h, base.Add(-20*24*time.Hour))
		}

		var batches [][]string
		err := s.purge(context.Background(), testenv.Patience, base, 14*24*time.Hour, 2, 1000, 3, 3,
			func(p []string) { batches = append(batches, p) })
		Expect(err).NotTo(HaveOccurred())
		want := [][]string{{"h0", "h1"}, {"h2", "h3"}, {"h4"}}
		Expect(batches).To(Equal(want), "purge batches = %v, want %v", batches, want)
		for _, table := range []string{"hosts", "host_resources", "bodies"} {
			var n int
			Expect(s.read.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n)).To(Succeed())
			Expect(n).To(BeEquivalentTo(0), "%s has %d rows after purging every host", table, n)
		}
	})

	It("Expiry Commits When Purge Times Out", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		base := time.Now()
		day := 24 * time.Hour
		replaceCat(t, s, catalog("silent", base.Add(-30*day), []wire.Resource{res(t, "Nagios_host", "silent", true, `{}`)}, nil))
		replaceCat(t, s, catalog("gone", base.Add(-30*day), nil, nil))
		deactivate(t, s, "gone", base.Add(-20*day))
		setLastSeen(t, s, "silent", base.Add(-8*day))

		var expired []string
		Expect(s.Expire(context.Background(), soon(), base, 7*day, func(e []string) { expired = e })).To(Succeed())
		called := false
		err := s.Purge(context.Background(), time.Nanosecond, base, 14*day, func([]string) { called = true })
		Expect(err).To(MatchError(ErrWriteTimeout), "Purge with no time = %v (after called %v), want ErrWriteTimeout and no hook", err, called)
		Expect(called).To(BeFalse(), "Purge with no time = %v (after called %v), want ErrWriteTimeout and no hook", err, called)
		Expect(expired).To(Equal([]string{"silent"}), "expired = %v", expired)
		_, e2 := status(t, s, "silent")
		Expect(e2.Valid).To(BeTrue(), "expiry did not commit")
		_, ok2 := exports(t, s)["silent"]
		Expect(ok2).To(BeFalse(), "expired host still exported")
		_, found2, _ := s.Host(context.Background(), "gone")
		Expect(found2).To(BeTrue(), "timed-out purge deleted a host")
	})

	// Checks that purge batches are cut by resource rows as well as hosts: a host
	// over the budget goes alone, and smaller hosts share a batch up to the
	// budget.
	It("Purge Batches By Row Budget", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		base := time.Now()
		for h, n := range map[string]int{"a": 5, "b": 2, "c": 2, "d": 1} {
			var rs []wire.Resource
			for i := range n {
				rs = append(rs, res(t, "File", fmt.Sprintf("/%s/%d", h, i), false, `{}`))
			}
			replaceCat(t, s, catalog(h, base.Add(-30*24*time.Hour), rs, nil))
			deactivate(t, s, h, base.Add(-20*24*time.Hour))
		}

		var batches [][]string
		err := s.purge(context.Background(), testenv.Patience, base, 14*24*time.Hour, 100, 4, 1000, 1000,
			func(p []string) { batches = append(batches, p) })
		Expect(err).NotTo(HaveOccurred())
		want := [][]string{{"a"}, {"b", "c"}, {"d"}}
		Expect(batches).To(Equal(want), "purge batches = %v, want %v", batches, want)
		n2 := s.ResourceCount()
		Expect(n2).To(BeEquivalentTo(0), "ResourceCount = %d after purging every host, want 0", n2)
		for _, table := range []string{"hosts", "host_resources", "bodies"} {
			var n int
			Expect(s.read.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n)).To(Succeed())
			Expect(n).To(BeEquivalentTo(0), "%s has %d rows after purging every host", table, n)
		}
	})

	// Runs the body sweep a batch at a time and, between two batches, stores a
	// catalog referencing one body ahead of the cursor (unreferenced until then)
	// and one the first batch already deleted. Neither may be lost: every
	// resource row must still find its body.
	It("Body GCCursor Safe With Interleaved Writes", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		base := time.Now()
		var rs []wire.Resource
		byDigest := map[string]wire.Resource{}
		for i := range 6 {
			r := res(t, "File", fmt.Sprintf("/f%d", i), false, `{}`)
			_, digest := r.Body()
			rs = append(rs, r)
			byDigest[digest] = r
		}
		digests := make([]string, 0, len(byDigest))
		for d := range byDigest {
			digests = append(digests, d)
		}
		sort.Strings(digests)
		replaceCat(t, s, catalog("old", base, rs, nil))
		replaceCat(t, s, catalog("old", base.Add(time.Minute), nil, nil))

		const batch = 2
		step := func(after []byte) (last []byte, examined int) {
			t.Helper()
			err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				var err error
				last, examined, err = gcBodiesBatch(ctx, tx, s.known, s.holders, after, batch)
				return nil, err
			})
			Expect(err).NotTo(HaveOccurred(), "gcBodiesBatch")
			return last, examined
		}
		cursor, n := step([]byte{})
		Expect(n).To(BeEquivalentTo(batch), "first batch examined %d up to %x, want %d up to %s", n, cursor, batch, digests[1])
		Expect(hex.EncodeToString(cursor)).To(BeEquivalentTo(digests[1]), "first batch examined %d up to %x, want %d up to %s", n, cursor, batch, digests[1])
		// digests[2] is ahead of the cursor and still unreferenced; digests[0]
		// is behind it and was deleted by the first batch.
		replaceCat(t, s, catalog("new", base, []wire.Resource{byDigest[digests[0]], byDigest[digests[2]]}, nil))
		for n == batch {
			cursor, n = step(cursor)
		}

		var left []string
		rows, err := s.read.Query(`SELECT lower(hex(digest)) FROM bodies ORDER BY digest`)
		Expect(err).NotTo(HaveOccurred())
		defer func() {
			Expect(rows.Close()).To(Succeed())
		}()
		for rows.Next() {
			var d string
			Expect(rows.Scan(&d)).To(Succeed())
			left = append(left, d)
		}
		Expect(rows.Err()).To(Succeed())
		want := []string{digests[0], digests[2]}
		Expect(left).To(Equal(want), "bodies after the sweep = %v, want the two referenced %v", left, want)
		var dangling int
		err2 := s.read.QueryRow(`SELECT count(*) FROM host_resources hr
WHERE NOT EXISTS (SELECT 1 FROM bodies b WHERE b.id = hr.body_id)`).Scan(&dangling)
		Expect(err2).NotTo(HaveOccurred())
		Expect(dangling).To(BeEquivalentTo(0), "%d resource rows reference a deleted body", dangling)
		stored, _ := storedCatalog(t, s, "new")
		Expect(stored).To(HaveLen(2), "host new reads back %d resources, want 2", len(stored))
	})

	// A sweep batch larger than the delete chunk deletes the unheld bodies
	// across several chunks and keeps the held ones, whichever chunk they fall in.
	It("Body GC Deletes Unheld Bodies Across Chunks", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		base := time.Now()
		total := 2*inListChunk + 100
		var rs []wire.Resource
		for i := range total {
			rs = append(rs, res(t, "File", fmt.Sprintf("/f%04d", i), false, `{}`))
		}
		replaceCat(t, s, catalog("old", base, rs, nil))
		var held []wire.Resource
		for i, r := range rs {
			if i%7 == 0 {
				held = append(held, r)
			}
		}
		replaceCat(t, s, catalog("old", base.Add(time.Minute), held, nil))

		var examined int
		err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			var err error
			_, examined, err = gcBodiesBatch(ctx, tx, s.known, s.holders, []byte{}, total)
			return nil, err
		})
		Expect(err).NotTo(HaveOccurred(), "gcBodiesBatch")
		Expect(examined).To(Equal(total))
		var left int
		Expect(s.read.QueryRow(`SELECT count(*) FROM bodies`).Scan(&left)).To(Succeed())
		Expect(left).To(Equal(len(held)), "bodies left after the sweep")
		stored, _ := storedCatalog(t, s, "old")
		Expect(stored).To(HaveLen(len(held)), "held resources must still read back")
	})

	// A body id the sweep frees is never given to a new body, so a read
	// across hosts that took the id before the sweep cannot pair it with
	// another body's holders.
	It("Body Id Not Reused After GC", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		base := time.Now()
		r1, r2, r3 := res(t, "File", "/1", false, `{}`), res(t, "File", "/2", false, `{}`), res(t, "File", "/3", false, `{}`)
		replaceCat(t, s, catalog("h", base, []wire.Resource{r1}, nil))
		replaceCat(t, s, catalog("h", base.Add(time.Minute), []wire.Resource{r1, r2}, nil))
		var highest int64
		Expect(s.read.QueryRow(`SELECT max(id) FROM bodies`).Scan(&highest)).To(Succeed())
		replaceCat(t, s, catalog("h", base.Add(2*time.Minute), []wire.Resource{r1}, nil))
		Expect(s.Purge(context.Background(), testenv.Patience, base, 14*24*time.Hour, nil)).To(Succeed())
		var left int64
		Expect(s.read.QueryRow(`SELECT max(id) FROM bodies`).Scan(&left)).To(Succeed())
		Expect(left).To(BeNumerically("<", highest), "the sweep should delete File[/2]'s body, the highest id")
		replaceCat(t, s, catalog("h", base.Add(3*time.Minute), []wire.Resource{r1, r3}, nil))
		var newID int64
		Expect(s.read.QueryRow(`SELECT max(id) FROM bodies`).Scan(&newID)).To(Succeed())
		Expect(newID).To(BeNumerically(">", highest), "File[/3]'s body reused a swept id")
	})

	// The `Body GCCursor Safe With Interleaved Writes` spec, for refs: a catalog
	// written between two sweep batches may name refs on either side of the
	// cursor, and no edge may be left naming a deleted ref.
	It("Ref GCCursor Safe With Interleaved Writes", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		base := time.Now()
		var rs []wire.Resource
		var es []wire.Edge
		for i := range 6 {
			rs = append(rs, res(t, "File", fmt.Sprintf("/f%d", i), false, `{}`))
			if i > 0 {
				es = append(es, edge(rs[i-1].Ref(), rs[i].Ref(), "before"))
			}
		}
		replaceCat(t, s, catalog("old", base, rs, es))
		replaceCat(t, s, catalog("old", base.Add(time.Minute), nil, nil))
		// The ref sweep runs after the body sweep, as in Purge: a ref is
		// unused once no body names it.
		err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			_, _, err := gcBodiesBatch(ctx, tx, s.known, s.holders, []byte{}, 1000)
			return nil, err
		})
		Expect(err).NotTo(HaveOccurred(), "gcBodiesBatch")
		titles, err := s.readStrings(context.Background(), `SELECT title FROM refs ORDER BY id`)
		Expect(err).NotTo(HaveOccurred(), "refs = %v, %v; want 6", titles, err)
		Expect(titles).To(HaveLen(6), "refs = %v, %v; want 6", titles, err)
		byTitle := map[string]wire.Resource{}
		for _, r := range rs {
			byTitle[r.Title] = r
		}

		const batch = 2
		step := func(after int64) (last int64, examined int) {
			t.Helper()
			err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				var err error
				last, examined, err = gcRefsBatch(ctx, tx, s.known, after, batch)
				return nil, err
			})
			Expect(err).NotTo(HaveOccurred(), "gcRefsBatch")
			return last, examined
		}
		cursor, n := step(0)
		Expect(n).To(BeEquivalentTo(batch), "first batch examined %d, want %d", n, batch)
		// titles[2] is ahead of the cursor and still unused; titles[0] is behind
		// it and was deleted by the first batch, so naming it again adds a ref.
		a, b := byTitle[titles[0]], byTitle[titles[2]]
		replaceCat(t, s, catalog("new", base, []wire.Resource{a, b}, []wire.Edge{edge(a.Ref(), b.Ref(), "before")}))
		for n == batch {
			cursor, n = step(cursor)
		}

		left, err := s.readStrings(context.Background(), `SELECT title FROM refs ORDER BY title`)
		Expect(err).NotTo(HaveOccurred())
		want := []string{titles[0], titles[2]}
		sort.Strings(want)
		Expect(left).To(Equal(want), "refs after the sweep = %v, want the two named %v", left, want)
		var dangling int
		err2 := s.read.QueryRow(`SELECT count(*) FROM edges e
WHERE NOT EXISTS (SELECT 1 FROM refs WHERE id = e.source_id)
OR NOT EXISTS (SELECT 1 FROM refs WHERE id = e.target_id)`).Scan(&dangling)
		Expect(err2).NotTo(HaveOccurred())
		Expect(dangling).To(BeEquivalentTo(0), "%d edges name a deleted ref", dangling)
		_, es2 := storedCatalog(t, s, "new")
		Expect(es2).To(HaveLen(1), "host new reads back %d edges, want 1", len(es2))
	})

	// Checks that facts reactivating a host with no exported resources still hand
	// the index the host's catalog environment.
	It("Reactivation Delta Without Exports Carries Environment", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		c := catalog("h", t0, []wire.Resource{res(t, "File", "/x", false, `{}`)}, nil)
		c.Environment = "staging"
		replaceCat(t, s, c)
		deactivate(t, s, "h", t0.Add(time.Minute))

		var deltas []ExportDelta
		_, err2 := s.ReplaceFacts(context.Background(), soon(), facts(t, "h", t0.Add(2*time.Minute), `{}`),
			func(d ExportDelta) { deltas = append(deltas, d) })
		Expect(err2).NotTo(HaveOccurred())
		want := []ExportDelta{{Certname: "h", Environment: "staging"}}
		Expect(deltas).To(Equal(want), "reactivation deltas = %+v, want %+v", deltas, want)
	})

	// Pins that every write adding or removing resource rows moves the count kept
	// in meta in its own transaction, and that Open reads that count rather than
	// counting host_resources (19 s at 115 million rows), counting only a store
	// that lacks it.
	It("Resource Count Kept In Meta", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		s := openTest(t, dir)
		check := func(s *Store, when string) {
			t.Helper()
			var rows int64
			var meta string
			Expect(s.read.QueryRow(`SELECT count(*) FROM host_resources`).Scan(&rows)).To(Succeed())
			err := s.read.QueryRow(`SELECT value FROM meta WHERE key = 'resource_count'`).Scan(&meta)
			Expect(err).NotTo(HaveOccurred(), "%s: meta resource_count: %v", when, err)
			Expect(meta).To(BeEquivalentTo(fmt.Sprint(rows)), "%s: meta %s, ResourceCount %d, rows %d", when, meta, s.ResourceCount(), rows)
			Expect(s.ResourceCount()).To(BeEquivalentTo(rows), "%s: meta %s, ResourceCount %d, rows %d", when, meta, s.ResourceCount(), rows)
		}
		check(s, "new store")
		x, y, z := res(t, "File", "/x", false, `{}`), res(t, "File", "/y", false, `{}`), res(t, "File", "/z", false, `{}`)
		replaceCat(t, s, catalog("a", t0, []wire.Resource{x, y, z}, nil))
		replaceCat(t, s, catalog("b", t0, []wire.Resource{x, y}, nil))
		check(s, "after adding")
		replaceCat(t, s, catalog("a", t0.Add(time.Minute), []wire.Resource{res(t, "File", "/x", false, `{"mode":"0644"}`)}, nil))
		check(s, "after a changed and removed resources")
		deactivate(t, s, "b", t0.Add(time.Hour))
		_, purged2 := expireAndPurge(t, s, t0.Add(30*24*time.Hour))
		Expect(purged2).To(Equal([]string{"b"}), "purged %v, want [b]", purged2)
		check(s, "after purge")
		replaceCat(t, s, catalog("c", t0.Add(31*24*time.Hour), []wire.Resource{x, y}, nil))
		check(s, "after a new host")
		// A catalog that reactivates its host and changes its resources.
		deactivate(t, s, "c", t0.Add(32*24*time.Hour))
		replaceCat(t, s, catalog("c", t0.Add(33*24*time.Hour), []wire.Resource{x, z, res(t, "File", "/w", false, `{}`)}, nil))
		check(s, "after a reactivating catalog")
		// A purge of several batches, each moving the count in its own
		// transaction.
		for i := range 5 {
			h := fmt.Sprintf("p%d", i)
			replaceCat(t, s, catalog(h, t0.Add(33*24*time.Hour), []wire.Resource{x, res(t, "File", "/"+h, false, `{}`)}, nil))
			deactivate(t, s, h, t0.Add(34*24*time.Hour))
		}
		check(s, "before a batched purge")
		var batches int
		err2 := s.purge(context.Background(), testenv.Patience, t0.Add(60*24*time.Hour), 14*24*time.Hour, 2, 1000, 3, 3,
			func([]string) { batches++ })
		Expect(err2).NotTo(HaveOccurred())
		Expect(batches).To(BeEquivalentTo(3), "purge ran %d host batches, want 3", batches)
		check(s, "after a batched purge")

		// A count Open did not take: Open reads meta, not host_resources.
		err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			_, err := tx.Exec(`UPDATE meta SET value = '12345' WHERE key = 'resource_count'`)
			return nil, err
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Close()).To(Succeed())
		s2 := openTest(t, dir)
		got := s2.ResourceCount()
		Expect(got).To(BeEquivalentTo(12345), "ResourceCount after reopen = %d, want the 12345 kept in meta", got)

		// A store without the count is counted once at Open.
		err = s2.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			_, err := tx.Exec(`DELETE FROM meta WHERE key = 'resource_count'`)
			return nil, err
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(s2.Close()).To(Succeed())
		check(openTest(t, dir), "after Open counted a store without the count")
	})
})

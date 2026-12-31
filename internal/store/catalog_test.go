package store

import (
	"context"
	"encoding/hex"
	"sort"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

func res(t testing.TB, typ, title string, exported bool, params string) wire.Resource {
	t.Helper()
	return wire.Resource{
		Type: typ, Title: title, Exported: exported,
		Tags: []string{"class", "node"}, File: "/etc/puppetlabs/code/site.pp", Line: 7,
		Parameters: mustParams(decodeValues(t, params)),
	}
}

func edge(src, dst wire.Ref, rel string) wire.Edge {
	return wire.Edge{Source: src, Target: dst, Relationship: rel}
}

func catalog(certname string, ts time.Time, rs []wire.Resource, es []wire.Edge) wire.Catalog {
	return wire.Catalog{
		Certname: certname, Environment: "production", Producer: "puppet.example.com",
		Version: "1", TransactionUUID: ts.String(), ProducerTimestamp: ts,
		Resources: rs, Edges: es,
	}
}

// replaceCat stores c and checks that after saw the same result.
func replaceCat(t testing.TB, s *Store, c wire.Catalog) CatalogResult {
	t.Helper()
	var seen *CatalogResult
	got, err := s.ReplaceCatalog(context.Background(), soon(), c, nil, func(r CatalogResult) { seen = &r })
	Expect(err).NotTo(HaveOccurred(), "ReplaceCatalog: %v", err)
	Expect(got.Applied).To(BeEquivalentTo(seen != nil), "Applied=%v but after called=%v", got.Applied, seen != nil)
	if seen != nil {
		Expect(*seen).To(Equal(got), "after saw %+v, returned %+v", *seen, got)
	}
	return got
}

// storedCatalog reads back a host's resources and edges.
func storedCatalog(t testing.TB, s *Store, certname string) (map[wire.Ref]wire.Resource, map[wire.Edge]bool) {
	t.Helper()
	rows, err := s.read.Query(`
		SELECT r.type, r.title, b.body FROM hosts h JOIN host_resources hr ON hr.host_id = h.id
		JOIN refs r ON r.id = hr.ref_id JOIN bodies b ON b.id = hr.body_id
		WHERE h.certname = ?`, certname)
	Expect(err).NotTo(HaveOccurred())
	defer func() {
		err2 := rows.Close()
		Expect(err2).NotTo(HaveOccurred())
	}()
	rs := map[wire.Ref]wire.Resource{}
	for rows.Next() {
		var typ, title, body string
		err2 := rows.Scan(&typ, &title, &body)
		Expect(err2).NotTo(HaveOccurred())
		r, err := wire.DecodeResourceBody([]byte(body))
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Ref()).To(BeEquivalentTo((wire.Ref{Type: typ, Title: title})), "row %s[%s] holds body of %s", typ, title, r.Ref())
		rs[r.Ref()] = r
	}
	err2 := rows.Err()
	Expect(err2).NotTo(HaveOccurred())
	erows, err := s.read.Query(`
		SELECT src.type, src.title, dst.type, dst.title, e.relationship
		FROM hosts h JOIN edges e ON e.host_id = h.id
		JOIN refs src ON src.id = e.source_id JOIN refs dst ON dst.id = e.target_id
		WHERE h.certname = ?`, certname)
	Expect(err).NotTo(HaveOccurred())
	defer func() {
		err3 := erows.Close()
		Expect(err3).NotTo(HaveOccurred())
	}()
	es := map[wire.Edge]bool{}
	for erows.Next() {
		var e wire.Edge
		var code int64
		err3 := erows.Scan(&e.Source.Type, &e.Source.Title, &e.Target.Type, &e.Target.Title, &code)
		Expect(err3).NotTo(HaveOccurred())
		e.Relationship, err3 = relName(code)
		Expect(err3).NotTo(HaveOccurred())
		es[e] = true
	}
	err3 := erows.Err()
	Expect(err3).NotTo(HaveOccurred())
	return rs, es
}

func assertStored(t testing.TB, s *Store, c wire.Catalog) {
	t.Helper()
	rs, es := storedCatalog(t, s, c.Certname)
	want := map[wire.Ref]wire.Resource{}
	for _, r := range c.Resources {
		want[r.Ref()] = r
	}
	Expect(rs).To(HaveLen(len(want)), "stored %d resources, want %d", len(rs), len(want))
	for ref, w := range want {
		g, ok := rs[ref]
		Expect(ok).To(BeTrue(), "%s not stored", ref)
		Expect(paramText(g.Parameters)).To(BeEquivalentTo(paramText(w.Parameters)), "%s stored as %+v, want %+v", ref, g, w)
		Expect(g.Exported).To(BeEquivalentTo(w.Exported), "%s stored as %+v, want %+v", ref, g, w)
		Expect(g.File).To(BeEquivalentTo(w.File), "%s stored as %+v, want %+v", ref, g, w)
		Expect(g.Line).To(BeEquivalentTo(w.Line), "%s stored as %+v, want %+v", ref, g, w)
		Expect(g.Tags).To(Equal(w.Tags), "%s stored as %+v, want %+v", ref, g, w)
	}
	wantEdges := map[wire.Edge]bool{}
	for _, e := range c.Edges {
		wantEdges[e] = true
	}
	Expect(es).To(Equal(wantEdges), "edges = %v, want %v", es, wantEdges)
}

func refs(rs ...wire.Resource) []wire.Ref {
	out := make([]wire.Ref, len(rs))
	for i, r := range rs {
		out[i] = r.Ref()
	}
	return out
}

func refStrings(rs []wire.Ref) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.String()
	}
	return out
}

func resStrings(rs []wire.Resource) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Ref().String()
	}
	return out
}

func sameStrings(t testing.TB, what string, got, want []string) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	w := append([]string(nil), want...)
	sort.Strings(w)
	Expect(got).To(Equal(w), "%s = %v, want %v (sorted)", what, got, w)
}

var _ = Describe("catalog", func() {
	It("Catalog Round Trip", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		pkg := res(t, "Package", "httpd", false, `{"ensure":"installed","big":18446744073709551616}`)
		svc := res(t, "Service", "httpd", false, `{"ensure":"running","enable":true,"deep":{"a":[1,{"b":null}]}}`)
		exp := res(t, "Nagios_host", "web01", true, `{"address":"10.0.0.1"}`)
		c := catalog("web01", t0, []wire.Resource{svc, pkg, exp}, []wire.Edge{
			edge(pkg.Ref(), svc.Ref(), "before"),
			edge(svc.Ref(), exp.Ref(), "notifies"),
		})
		got := replaceCat(t, s, c)
		Expect(got.Applied).To(BeTrue(), "result %+v", got)
		Expect(got.Unchanged).To(BeFalse(), "result %+v", got)
		sameStrings(t, "Added", refStrings(got.Added), refStrings(refs(svc, pkg, exp)))
		Expect(len(got.Removed)+len(got.Changed)).To(BeEquivalentTo(0), "Removed=%v Changed=%v", got.Removed, got.Changed)
		Expect(got.Exports.Certname).To(BeEquivalentTo("web01"), "delta header %+v", got.Exports)
		Expect(got.Exports.Environment).To(BeEquivalentTo("production"), "delta header %+v", got.Exports)
		sameStrings(t, "Upserts", resStrings(got.Exports.Upserts), []string{"Nagios_host[web01]"})
		Expect(got.Exports.Deletes).To(BeEmpty(), "Deletes = %v", got.Exports.Deletes)
		assertStored(t, s, c)

		var env, digest string
		var pts, catAt, lastSeen int64
		err := s.read.QueryRow(`SELECT catalog_environment, lower(hex(catalog_digest)), catalog_producer_ts, catalog_at, last_seen
		FROM hosts WHERE certname = 'web01'`).Scan(&env, &digest, &pts, &catAt, &lastSeen)
		Expect(err).NotTo(HaveOccurred())
		wantDigest := c.ContentDigest()
		Expect(env).To(BeEquivalentTo("production"), "host row env=%q digest=%q pts=%d catalog_at=%d last_seen=%d", env, digest, pts, catAt, lastSeen)
		Expect(digest).To(BeEquivalentTo(wantDigest), "host row env=%q digest=%q pts=%d catalog_at=%d last_seen=%d", env, digest, pts, catAt, lastSeen)
		Expect(pts).To(BeEquivalentTo(t0.UnixMilli()), "host row env=%q digest=%q pts=%d catalog_at=%d last_seen=%d", env, digest, pts, catAt, lastSeen)
		Expect(catAt).NotTo(BeEquivalentTo(0), "host row env=%q digest=%q pts=%d catalog_at=%d last_seen=%d", env, digest, pts, catAt, lastSeen)
		Expect(lastSeen).To(BeEquivalentTo(catAt), "host row env=%q digest=%q pts=%d catalog_at=%d last_seen=%d", env, digest, pts, catAt, lastSeen)
	})

	It("Unchanged Catalog Skipped", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		a := res(t, "File", "/a", false, `{"content":"x"}`)
		b := res(t, "File", "/b", true, `{"content":"y"}`)
		c := catalog("h", t0, []wire.Resource{a, b}, []wire.Edge{edge(a.Ref(), b.Ref(), "before")})
		replaceCat(t, s, c)

		again := catalog("h", t0.Add(time.Minute), []wire.Resource{b, a}, []wire.Edge{edge(a.Ref(), b.Ref(), "before")})
		again.TransactionUUID, again.CatalogUUID, again.Version = "other-txn", "other-cat", "2"
		before := totalChanges(t, s)
		got := replaceCat(t, s, again)
		d := totalChanges(t, s) - before
		Expect(d).To(BeEquivalentTo(1), "unchanged catalog changed %d rows, want 1 (host only)", d)
		Expect(got.Applied).To(BeTrue(), "result %+v", got)
		Expect(got.Unchanged).To(BeTrue(), "result %+v", got)
		Expect(len(got.Added)+len(got.Removed)+len(got.Changed)).To(BeEquivalentTo(0), "result %+v", got)
		Expect(got.Exports.Certname).To(BeEquivalentTo("h"), "unchanged catalog delta %+v, want empty", got.Exports)
		Expect(len(got.Exports.Upserts)+len(got.Exports.Deletes)).To(BeEquivalentTo(0), "unchanged catalog delta %+v, want empty", got.Exports)
		var pts int64
		Expect(s.read.QueryRow(`SELECT catalog_producer_ts FROM hosts WHERE certname = 'h'`).Scan(&pts)).To(Succeed())
		Expect(pts).To(BeEquivalentTo(again.ProducerTimestamp.UnixMilli()), "catalog_producer_ts = %d, want the unchanged catalog's %d", pts, again.ProducerTimestamp.UnixMilli())
		// The recorded timestamp is what later staleness checks compare with.
		r := replaceCat(t, s, catalog("h", t0.Add(30*time.Second), []wire.Resource{a}, nil))
		Expect(r.Applied).To(BeFalse(), "catalog older than the unchanged one was applied")
	})

	It("Catalog Diff", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		keep := res(t, "File", "/keep", false, `{"mode":"0644"}`)
		change := res(t, "File", "/change", false, `{"mode":"0644"}`)
		gone := res(t, "File", "/gone", false, `{}`)
		replaceCat(t, s, catalog("h", t0, []wire.Resource{keep, change, gone}, []wire.Edge{
			edge(keep.Ref(), change.Ref(), "before"),
			edge(keep.Ref(), gone.Ref(), "before"),
		}))

		changed := res(t, "File", "/change", false, `{"mode":"0600"}`)
		added := res(t, "File", "/added", false, `{}`)
		c2 := catalog("h", t0.Add(time.Minute), []wire.Resource{keep, changed, added}, []wire.Edge{
			edge(keep.Ref(), changed.Ref(), "before"),
			edge(keep.Ref(), added.Ref(), "notifies"),
		})
		before := totalChanges(t, s)
		got := replaceCat(t, s, c2)
		// host 1 + bodies 2 (changed, added) + their body_tags 4 (two tags each) +
		// host_resources 3 (update, insert, delete) + edges 2 (one deleted, one
		// inserted) + refs 1 (File[/added], new to the store).
		d := totalChanges(t, s) - before
		Expect(d).To(BeEquivalentTo(13), "diff write changed %d rows, want 13", d)
		Expect(got.Applied).To(BeTrue(), "result %+v", got)
		Expect(got.Unchanged).To(BeFalse(), "result %+v", got)
		sameStrings(t, "Added", refStrings(got.Added), []string{"File[/added]"})
		sameStrings(t, "Removed", refStrings(got.Removed), []string{"File[/gone]"})
		sameStrings(t, "Changed", refStrings(got.Changed), []string{"File[/change]"})
		Expect(len(got.Exports.Upserts)+len(got.Exports.Deletes)).To(BeEquivalentTo(0), "no exported resource changed, delta %+v", got.Exports)
		assertStored(t, s, c2)
	})

	It("Catalog Export Delta", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		same := res(t, "Nagios_host", "same", true, `{}`)
		edit := res(t, "Nagios_host", "edit", true, `{"v":1}`)
		drop := res(t, "Nagios_host", "drop", true, `{}`)
		unexport := res(t, "Nagios_host", "unexport", true, `{}`)
		export := res(t, "Nagios_host", "export", false, `{}`)
		local := res(t, "File", "/local", false, `{}`)
		replaceCat(t, s, catalog("h", t0, []wire.Resource{same, edit, drop, unexport, export, local}, nil))

		edit2 := res(t, "Nagios_host", "edit", true, `{"v":2}`)
		unexport2 := res(t, "Nagios_host", "unexport", false, `{}`)
		export2 := res(t, "Nagios_host", "export", true, `{}`)
		fresh := res(t, "Nagios_host", "fresh", true, `{}`)
		local2 := res(t, "File", "/local", false, `{"changed":true}`)
		c2 := catalog("h", t0.Add(time.Minute), []wire.Resource{same, edit2, unexport2, export2, fresh, local2}, nil)
		c2.Environment = "staging"
		got := replaceCat(t, s, c2)
		Expect(got.Exports.Environment).To(BeEquivalentTo("staging"), "delta environment %q", got.Exports.Environment)
		sameStrings(t, "Upserts", resStrings(got.Exports.Upserts),
			[]string{"Nagios_host[edit]", "Nagios_host[export]", "Nagios_host[fresh]"})
		sameStrings(t, "Deletes", refStrings(got.Exports.Deletes), []string{"Nagios_host[drop]", "Nagios_host[unexport]"})
		for _, u := range got.Exports.Upserts {
			Expect(u.Ref() == edit2.Ref() && paramText(u.Parameters) != `{"v":2}`).To(BeFalse(), "upsert carries old parameters %s", paramText(u.Parameters))
		}
	})

	It("Bodies Shared", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		shared := res(t, "File", "/etc/motd", false, `{"content":"hi"}`)
		own1 := res(t, "File", "/one", false, `{}`)
		own2 := res(t, "File", "/two", false, `{}`)
		replaceCat(t, s, catalog("h1", t0, []wire.Resource{shared, own1}, nil))
		replaceCat(t, s, catalog("h2", t0, []wire.Resource{shared, own2}, nil))
		var n, sharedRows int
		Expect(s.read.QueryRow(`SELECT count(*) FROM bodies`).Scan(&n)).To(Succeed())
		sharedDigest := shared.BodyDigest()
		Expect(s.read.QueryRow(`SELECT count(*) FROM bodies WHERE lower(hex(digest)) = ?`, sharedDigest).Scan(&sharedRows)).To(Succeed())
		Expect(n).To(BeEquivalentTo(3), "bodies = %d (shared rows %d), want 3 (1)", n, sharedRows)
		Expect(sharedRows).To(BeEquivalentTo(1), "bodies = %d (shared rows %d), want 3 (1)", n, sharedRows)
	})

	It("Older Catalog Ignored", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		newer := catalog("h", t0, []wire.Resource{res(t, "File", "/new", true, `{}`)}, nil)
		replaceCat(t, s, newer)
		got := replaceCat(t, s, catalog("h", t0.Add(-time.Second), []wire.Resource{res(t, "File", "/old", true, `{}`)}, nil))
		Expect(got.Applied).To(BeFalse(), "older catalog result %+v", got)
		Expect(got.Unchanged).To(BeFalse(), "older catalog result %+v", got)
		Expect(len(got.Added)+len(got.Removed)+len(got.Changed)).To(BeEquivalentTo(0), "older catalog result %+v", got)
		Expect(len(got.Exports.Upserts)+len(got.Exports.Deletes)).To(BeEquivalentTo(0), "older catalog result %+v", got)
		assertStored(t, s, newer)
	})

	It("Catalog Environment Change", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		r := res(t, "File", "/a", false, `{}`)
		replaceCat(t, s, catalog("h", t0, []wire.Resource{r}, nil))
		c2 := catalog("h", t0.Add(time.Minute), []wire.Resource{r}, nil)
		c2.Environment = "staging"
		got := replaceCat(t, s, c2)
		Expect(got.Unchanged).To(BeFalse(), "result %+v", got)
		Expect(len(got.Added)+len(got.Removed)+len(got.Changed)).To(BeEquivalentTo(0), "result %+v", got)
		var env, digest string
		Expect(s.read.QueryRow(`SELECT catalog_environment, lower(hex(catalog_digest)) FROM hosts WHERE certname = 'h'`).Scan(&env, &digest)).To(Succeed())
		wantDigest := c2.ContentDigest()
		Expect(env).To(BeEquivalentTo("staging"), "env=%q digest=%q", env, digest)
		Expect(digest).To(BeEquivalentTo(wantDigest), "env=%q digest=%q", env, digest)
	})

	// Checks that after (which hands the delta to the export index) and
	// ReplaceCatalog's caller get separate slices, so one cannot change what the
	// other holds.
	It("Catalog After Gets Own Slices", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		keep := res(t, "Nagios_host", "keep", true, `{}`)
		drop := res(t, "Nagios_host", "drop", true, `{}`)
		edit := res(t, "File", "/edit", false, `{"v":1}`)
		replaceCat(t, s, catalog("h", t0, []wire.Resource{keep, drop, edit}, nil))

		fresh := res(t, "Nagios_host", "fresh", true, `{}`)
		edit2 := res(t, "File", "/edit", false, `{"v":2}`)
		clobber := wire.Ref{Type: "Clobbered", Title: "by after"}
		got, err := s.ReplaceCatalog(context.Background(), soon(), catalog("h", t0.Add(time.Minute), []wire.Resource{keep, fresh, edit2}, nil), nil,
			func(r CatalogResult) {
				for _, refs := range [][]wire.Ref{r.Added, r.Removed, r.Changed, r.Exports.Deletes} {
					for i := range refs {
						refs[i] = clobber
					}
				}
				for i := range r.Exports.Upserts {
					r.Exports.Upserts[i] = wire.Resource{Type: clobber.Type, Title: clobber.Title}
				}
			})
		Expect(err).NotTo(HaveOccurred())
		sameStrings(t, "Added", refStrings(got.Added), []string{"Nagios_host[fresh]"})
		sameStrings(t, "Removed", refStrings(got.Removed), []string{"Nagios_host[drop]"})
		sameStrings(t, "Changed", refStrings(got.Changed), []string{"File[/edit]"})
		sameStrings(t, "Upserts", resStrings(got.Exports.Upserts), []string{"Nagios_host[fresh]"})
		sameStrings(t, "Deletes", refStrings(got.Exports.Deletes), []string{"Nagios_host[drop]"})
	})

	// Pins the v4 storage of every digest: 32 raw bytes, read back as the hex
	// digest the rest of vx-muro uses.
	It("Digests Stored As Blobs", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		r := res(t, "File", "/x", false, `{}`)
		c := catalog("h", t0, []wire.Resource{r}, nil)
		collected := dg("collected")
		_, err2 := s.ReplaceCatalog(context.Background(), soon(), c,
			[]CollectionRecord{rec("h", "Sshkey", "f", collected)}, nil)
		Expect(err2).NotTo(HaveOccurred())
		body := r.BodyDigest()
		content := c.ContentDigest()
		for _, tt := range []struct{ table, column, want string }{
			{"bodies", "digest", body},
			{"body_tags", "digest", body},
			{"hosts", "catalog_digest", content},
			{"collections", "digest", collected},
		} {
			var typ string
			var raw []byte
			err3 := s.read.QueryRow(`SELECT typeof(`+tt.column+`), `+tt.column+` FROM `+tt.table+` LIMIT 1`).Scan(&typ, &raw)
			Expect(err3).NotTo(HaveOccurred(), "%s.%s: %v", tt.table, tt.column, err3)
			Expect(typ).To(BeEquivalentTo("blob"), "%s.%s = %s %x, want the 32-byte blob of %s", tt.table, tt.column, typ, raw, tt.want)
			Expect(raw).To(HaveLen(32), "%s.%s = %s %x, want the 32-byte blob of %s", tt.table, tt.column, typ, raw, tt.want)
			Expect(hex.EncodeToString(raw)).To(BeEquivalentTo(tt.want), "%s.%s = %s %x, want the 32-byte blob of %s", tt.table, tt.column, typ, raw, tt.want)
		}
		got := collectionsOf(t, s, "h")
		Expect(got).To(HaveLen(1), "Collections = %+v, want digest %s", got, collected)
		Expect(got[0].Digest).To(BeEquivalentTo(collected), "Collections = %+v, want digest %s", got, collected)
		bad := []CollectionRecord{rec("h", "Sshkey", "f", "not hex")}
		_, err3 := s.ReplaceCatalog(context.Background(), soon(), catalog("h", t0.Add(time.Minute), nil, nil), bad, nil)
		Expect(err3).To(HaveOccurred(), "ReplaceCatalog stored a collection digest that is not a sha256 hex digest")
	})

	// Checks that the store refuses, as well as wire's decoder, an edge naming a
	// resource the catalog lacks: the ref sweep relies on every edge joining two
	// of its host's resources.
	DescribeTable("Catalog Edge To Absent Resource Refused",
		func(edgeToAbsent func(a, absent wire.Ref) wire.Edge) {
			t := GinkgoTB()
			s := openTest(t, t.TempDir())
			a := res(t, "File", "/a", false, `{}`)
			absent := wire.Ref{Type: "File", Title: "/absent"}
			c := catalog("h", t0, []wire.Resource{a}, []wire.Edge{edgeToAbsent(a.Ref(), absent)})
			_, err2 := s.ReplaceCatalog(context.Background(), soon(), c, nil, nil)
			Expect(err2).To(HaveOccurred(), "ReplaceCatalog = %v, want an error naming File[/absent]", err2)
			Expect(err2.Error()).To(ContainSubstring("File[/absent]"), "ReplaceCatalog = %v, want an error naming File[/absent]", err2)
			_, found2, err3 := s.Host(context.Background(), "h")
			Expect(err3).NotTo(HaveOccurred(), "host stored after a refused catalog: found %v, %v", found2, err3)
			Expect(found2).To(BeFalse(), "host stored after a refused catalog: found %v, %v", found2, err3)
		},
		Entry("source", func(a, absent wire.Ref) wire.Edge { return edge(absent, a, "before") }),
		Entry("target", func(a, absent wire.Ref) wire.Edge { return edge(a, absent, "before") }),
	)

	// An edge's relationship is stored as its schema 6 code (relCode) and read
	// back as its name (relName); a relationship outside the closed set has
	// no code, so a catalog carrying one is not stored.
	DescribeTable("edge relationships round-trip",
		func(rel string, code int64) {
			t := GinkgoTB()
			got, err := relCode(rel)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(code))
			name, err := relName(code)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(Equal(rel))
			s := openTest(t, t.TempDir())
			a, b := res(t, "File", "/a", false, `{}`), res(t, "File", "/b", false, `{}`)
			_, err = s.ReplaceCatalog(context.Background(), soon(),
				catalog("h", t0, []wire.Resource{a, b}, []wire.Edge{edge(a.Ref(), b.Ref(), rel)}), nil, nil)
			Expect(err).NotTo(HaveOccurred())
			edges, err := s.Edges(context.Background(), "h")
			Expect(err).NotTo(HaveOccurred())
			Expect(edges).To(Equal([]wire.Edge{edge(a.Ref(), b.Ref(), rel)}))
		},
		Entry("contains", "contains", int64(1)),
		Entry("before", "before", int64(2)),
		Entry("required-by", "required-by", int64(3)),
		Entry("notifies", "notifies", int64(4)),
		Entry("subscription-of", "subscription-of", int64(5)),
	)

	DescribeTable("a relationship outside the closed set has no code and its catalog is refused",
		func(rel string) {
			t := GinkgoTB()
			got, err := relCode(rel)
			Expect(err).To(HaveOccurred(), "relCode(%q) = %d, want refused", rel, got)
			s := openTest(t, t.TempDir())
			a, b := res(t, "File", "/a", false, `{}`), res(t, "File", "/b", false, `{}`)
			_, err = s.ReplaceCatalog(context.Background(), soon(),
				catalog("h", t0, []wire.Resource{a, b}, []wire.Edge{edge(a.Ref(), b.Ref(), rel)}), nil, nil)
			Expect(err).To(HaveOccurred(), "catalog with relationship %q stored", rel)
		},
		Entry("requires", "requires"),
	)

	DescribeTable("relationship code outside the set refused",
		func(code int64) {
			name, err := relName(code)
			Expect(err).To(HaveOccurred(), "relName(%d) = %q, want refused", code, name)
		},
		Entry("zero", int64(0)),
		Entry("past the last", int64(6)),
		Entry("negative", int64(-1)),
	)

	// Checks that a catalog prepared away from the writer (prepareCatalog) and
	// applied later (ApplyCatalog) is stored as ReplaceCatalog stores it, and
	// that a catalog that cannot be stored is refused by prepareCatalog, before
	// the store is involved.
	It("Prepare Then Apply Catalog", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		a := res(t, "File", "/a", false, `{"ensure":"file"}`)
		b := res(t, "Service", "b", true, `{"ensure":"running"}`)
		c := catalog("web", t0, []wire.Resource{a, b}, []wire.Edge{edge(a.Ref(), b.Ref(), "before")})
		p, err := prepareCatalog(c, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		got, err := s.ApplyCatalog(context.Background(), soon(), p, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Applied).To(BeTrue(), "result = %+v, want applied, 2 added, 1 export", got)
		Expect(got.Added).To(HaveLen(2), "result = %+v, want applied, 2 added, 1 export", got)
		Expect(got.Exports.Upserts).To(HaveLen(1), "result = %+v, want applied, 2 added, 1 export", got)
		assertStored(t, s, c)

		bad := catalog("web", t0, []wire.Resource{a}, []wire.Edge{edge(a.Ref(), b.Ref(), "before")})
		_, err2 := prepareCatalog(bad, nil, nil)
		Expect(err2).To(HaveOccurred(), "edge to an absent resource: err = %v", err2)
		Expect(err2.Error()).To(ContainSubstring("absent resource"), "edge to an absent resource: err = %v", err2)

		long := strings.Repeat("x", 100_000)
		absent := wire.Ref{Type: "File", Title: long}
		_, err3 := prepareCatalog(catalog(long, t0, []wire.Resource{a}, []wire.Edge{edge(a.Ref(), absent, "before")}), nil, nil)
		Expect(err3).To(MatchError(ContainSubstring("absent resource")))
		Expect(len(err3.Error())).To(BeNumerically("<", 8<<10), "the error repeats long text whole")
	})

	// hosts.id is AUTOINCREMENT, which an upsert advances even when it only
	// updates; host ids must be used up by new hosts only.
	It("Known Host Commands Use Up No Host Id", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ids := func(certname string) (id, seq int64) {
			Expect(s.read.QueryRow(`SELECT id, (SELECT seq FROM sqlite_sequence WHERE name = 'hosts')
				FROM hosts WHERE certname = ?`, certname).Scan(&id, &seq)).To(Succeed())
			return id, seq
		}
		a := res(t, "File", "/a", false, `{"ensure":"file"}`)
		b := res(t, "File", "/b", false, `{"ensure":"file"}`)

		replace(t, s, facts(t, "web01", t0, `{"v":1}`))
		id, seq := ids("web01")
		Expect([]int64{id, seq}).To(Equal([]int64{1, 1}), "new host: id, seq")

		replace(t, s, facts(t, "web01", t0.Add(time.Minute), `{"v":2}`))
		replace(t, s, facts(t, "web01", t0.Add(2*time.Minute), `{"v":2}`))
		replaceCat(t, s, catalog("web01", t0, []wire.Resource{a}, nil))
		replaceCat(t, s, catalog("web01", t0.Add(time.Minute), []wire.Resource{a, b}, nil))
		got := replaceCat(t, s, catalog("web01", t0.Add(2*time.Minute), []wire.Resource{a, b}, nil))
		Expect(got.Unchanged).To(BeTrue(), "result %+v", got)
		id, seq = ids("web01")
		Expect([]int64{id, seq}).To(Equal([]int64{1, 1}), "known host: id, seq")

		replaceCat(t, s, catalog("web02", t0, []wire.Resource{a}, nil))
		id, seq = ids("web02")
		Expect([]int64{id, seq}).To(Equal([]int64{2, 2}), "second host, catalog first: id, seq")
		replace(t, s, facts(t, "web02", t0, `{"v":1}`))
		replace(t, s, facts(t, "web03", t0, `{"v":1}`))
		id, seq = ids("web03")
		Expect([]int64{id, seq}).To(Equal([]int64{3, 3}), "third host: id, seq")
	})
})

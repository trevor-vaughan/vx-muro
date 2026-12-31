package store

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// estateHosts is how many hosts crossHostEstate stores: the first five in
// certname order are then deactivated and the next three expired.
const estateHosts = 40

// estateName is the certname of the estate's host i.
func estateName(i int) string { return fmt.Sprintf("node%02d.example", i) }

// estateResource is a resource with the given tags, exported or not, whose
// body varies with v.
func estateResource(typ, title string, exported bool, v int, tags ...string) wire.Resource {
	return wire.Resource{Type: typ, Title: title, Exported: exported, Tags: tags,
		File: "/etc/puppetlabs/code/site.pp", Line: 3, Parameters: mustParams(map[string]any{"v": v})}
}

// crossHostEstate stores, from a fixed seed, the catalogs of estateHosts
// hosts in an order unrelated to their certnames (so host ids are too):
// Class[Base], one body for all; six shared files with three bodies each,
// half tagged web; a Notify of the host's own; Service[svc] on about half;
// an exported Sshkey of the host's own; and on a quarter an exported
// File[/export/common] with two bodies. Each host's environment is one of
// three. Five hosts are then deactivated and three expired, and one more
// host's catalog drops a shared file and its Sshkey, so bodies held by no
// host exist.
func crossHostEstate(s *Store) {
	t := GinkgoTB()
	t.Helper()
	rng := rand.New(rand.NewPCG(4, 2))
	for _, i := range rng.Perm(estateHosts) {
		rs := []wire.Resource{
			estateResource("Class", "Base", false, 0, "base", "class"),
			estateResource("Notify", "own-"+estateName(i), false, i, "own"),
			estateResource("Sshkey", estateName(i), true, i, "ssh"),
		}
		for k := range 6 {
			tags := []string{"file"}
			if k%2 == 0 {
				tags = append(tags, "web")
			}
			rs = append(rs, estateResource("File", fmt.Sprintf("/etc/shared/f%d", k), false, rng.IntN(3), tags...))
		}
		if rng.IntN(2) == 0 {
			rs = append(rs, estateResource("Service", "svc", false, rng.IntN(2), "db", "web"))
		}
		if i%4 == 0 {
			rs = append(rs, estateResource("File", "/export/common", true, rng.IntN(2), "ssh", "file"))
		}
		c := catalog(estateName(i), t0, rs, nil)
		c.Environment = fmt.Sprintf("env%d", i%3)
		replaceCat(t, s, c)
	}
	for i := range 5 {
		deactivate(t, s, estateName(i), t0.Add(time.Hour))
	}
	now := time.Now()
	for i := 5; i < 8; i++ {
		setLastSeen(t, s, estateName(i), now.Add(-8*24*time.Hour))
	}
	Expect(s.Expire(context.Background(), soon(), now, 7*24*time.Hour, nil)).To(Succeed())
	// node39 drops File[/etc/shared/f0] and its Sshkey: their bodies, if no
	// other host holds them, are held by none.
	c := catalog(estateName(39), t0.Add(time.Minute), []wire.Resource{
		estateResource("Class", "Base", false, 0, "base", "class"),
		estateResource("Notify", "own-"+estateName(39), false, 39, "own"),
	}, nil)
	replaceCat(t, s, c)
}

// oracleResources is every row f matches across hosts, read with plain joins
// over the tables and sorted by f's sort columns, each with its sort key.
func oracleResources(s *Store, f ResourceFilter) []ResourceKey {
	rows, err := s.read.Query(`
		SELECT lower(hex(b.digest)), h.certname, r.type, r.title
		FROM host_resources hr
		JOIN hosts h ON h.id = hr.host_id
		JOIN bodies b ON b.id = hr.body_id
		JOIN refs r ON r.id = hr.ref_id
		WHERE h.deactivated_at IS NULL AND h.expired_at IS NULL
		  AND (?1 = '' OR r.type = ?1) AND (?2 = '' OR r.title = ?2)
		  AND (?3 = '' OR EXISTS (SELECT 1 FROM body_tags bt WHERE bt.digest = b.digest AND bt.tag = ?3))`,
		f.Type, f.Title, f.Tag)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(rows.Close()).To(Succeed()) }()
	var out []ResourceKey
	for rows.Next() {
		var digest string
		var k ResourceKey
		Expect(rows.Scan(&digest, &k.Certname, &k.Type, &k.Title)).To(Succeed())
		for _, col := range f.sortColumns() {
			k.SortKey = append(k.SortKey, map[string]string{
				"bt.digest": digest, "h.certname": k.Certname, "r.type": k.Type, "r.title": k.Title,
			}[col])
		}
		out = append(out, k)
	}
	Expect(rows.Err()).To(Succeed())
	slices.SortFunc(out, func(a, b ResourceKey) int { return slices.Compare(a.SortKey, b.SortKey) })
	return out
}

// pageThrough reads every page of f's list, limit rows at a time, each page
// after the last row's sort key, and expects it to be the oracle's.
func pageThrough(s *Store, f ResourceFilter, limit int, want []ResourceKey) {
	var after []string
	for page := 0; ; page++ {
		got, err := s.Resources(context.Background(), f, after, limit)
		Expect(err).NotTo(HaveOccurred(), "page %d of %+v after %q", page, f, after)
		wantPage := want[min(len(want), page*limit):min(len(want), (page+1)*limit)]
		if len(wantPage) == 0 {
			Expect(got).To(BeEmpty(), "page %d of %+v after %q", page, f, after)
		} else {
			Expect(got).To(Equal(slices.Clip(wantPage)), "page %d of %+v after %q", page, f, after)
		}
		if len(got) < limit {
			return
		}
		after = got[len(got)-1].SortKey
	}
}

// expectNoScan expects query's plan, with args bound, not to scan
// host_resources.
func expectNoScan(s *Store, query string, args ...any) {
	plan := queryPlan(GinkgoTB(), s, query, args...)
	Expect(plan).NotTo(MatchRegexp(`SCAN (hr|host_resources)\b`), "plan scans host_resources:\n%s\nquery:\n%s", plan, query)
}

// sortedIDs is the distinct integers query returns, sorted.
func sortedIDs(s *Store, query string) []int64 {
	rows, err := s.read.Query(query)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(rows.Close()).To(Succeed()) }()
	var out []int64
	for rows.Next() {
		var id int64
		Expect(rows.Scan(&id)).To(Succeed())
		out = append(out, id)
	}
	Expect(rows.Err()).To(Succeed())
	slices.Sort(out)
	return slices.Compact(out)
}

var _ = Describe("cross-host reads", func() {
	Describe("on a fixed estate", Ordered, func() {
		var s *Store
		BeforeAll(func() {
			t := GinkgoTB()
			s = openTest(t, t.TempDir())
			crossHostEstate(s)
		})

		DescribeTable("Resources across hosts equals the oracle, page by page",
			func(f ResourceFilter, limit int) {
				want := oracleResources(s, f)
				Expect(want).NotTo(BeEmpty(), "the estate has no rows for %+v", f)
				pageThrough(s, f, limit, want)
			},
			Entry("no filter, 1 a page", ResourceFilter{}, 1),
			Entry("no filter, 7 a page", ResourceFilter{}, 7),
			Entry("no filter, 1,000 a page", ResourceFilter{}, 1000),
			Entry("type, 1 a page", ResourceFilter{Type: "File"}, 1),
			Entry("type, 7 a page", ResourceFilter{Type: "File"}, 7),
			Entry("type, 1,000 a page", ResourceFilter{Type: "File"}, 1000),
			Entry("type and title, 1 a page", ResourceFilter{Type: "File", Title: "/etc/shared/f2"}, 1),
			Entry("type and title, 7 a page", ResourceFilter{Type: "File", Title: "/etc/shared/f2"}, 7),
			Entry("type and title, 1,000 a page", ResourceFilter{Type: "File", Title: "/etc/shared/f2"}, 1000),
			Entry("tag, 1 a page", ResourceFilter{Tag: "web"}, 1),
			Entry("tag, 7 a page", ResourceFilter{Tag: "web"}, 7),
			Entry("tag, 1,000 a page", ResourceFilter{Tag: "web"}, 1000),
			Entry("tag and type, 1 a page", ResourceFilter{Tag: "web", Type: "File"}, 1),
			Entry("tag and type, 7 a page", ResourceFilter{Tag: "web", Type: "File"}, 7),
			Entry("tag and type, 1,000 a page", ResourceFilter{Tag: "web", Type: "File"}, 1000),
			Entry("tag, type and title, 1 a page", ResourceFilter{Tag: "web", Type: "File", Title: "/etc/shared/f2"}, 1),
			Entry("tag, type and title, 7 a page", ResourceFilter{Tag: "web", Type: "File", Title: "/etc/shared/f2"}, 7),
			Entry("tag, type and title, 1,000 a page", ResourceFilter{Tag: "web", Type: "File", Title: "/etc/shared/f2"}, 1000),
		)

		DescribeTable("a tag cursor continues after itself in either hex case",
			func(hexCase func(string) string) {
				f := ResourceFilter{Tag: "web"}
				want := oracleResources(s, f)
				Expect(len(want)).To(BeNumerically(">", 4))
				after := slices.Clone(want[2].SortKey)
				after[0] = hexCase(after[0])
				got, err := s.Resources(context.Background(), f, after, 1000)
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(want[3:]))
			},
			Entry("lower case, as next links give it", strings.ToLower),
			Entry("upper case", strings.ToUpper),
		)

		DescribeTable("a tag cursor whose type or title is not its body's is refused",
			func(tamper func(after []string)) {
				f := ResourceFilter{Tag: "web"}
				want := oracleResources(s, f)
				Expect(len(want)).To(BeNumerically(">", 4))
				after := slices.Clone(want[2].SortKey)
				tamper(after)
				got, err := s.Resources(context.Background(), f, after, 1000)
				Expect(err).To(MatchError(ErrBadSortKey))
				Expect(got).To(BeEmpty())
			},
			Entry("another type", func(after []string) { after[2] = "Package" }),
			Entry("another title", func(after []string) { after[3] += "-other" }),
			Entry("both empty", func(after []string) { after[2], after[3] = "", "" }),
		)

		It("Holders equals the oracle, inactive hosts included", func() {
			titles := []string{"/etc/shared/f0", "/etc/shared/f3", "/export/common", "/absent", "/etc/shared/f0"}
			rows, err := s.read.Query(`
				SELECT r.title, h.certname
				FROM host_resources hr JOIN hosts h ON h.id = hr.host_id JOIN refs r ON r.id = hr.ref_id
				WHERE r.type = 'File' AND r.title IN ('/etc/shared/f0', '/etc/shared/f3', '/export/common', '/absent')
				ORDER BY r.title, h.certname`)
			Expect(err).NotTo(HaveOccurred())
			want := map[string][]string{}
			for rows.Next() {
				var title, certname string
				Expect(rows.Scan(&title, &certname)).To(Succeed())
				want[title] = append(want[title], certname)
			}
			Expect(rows.Err()).To(Succeed())
			Expect(rows.Close()).To(Succeed())
			Expect(want["/etc/shared/f0"]).To(ContainElement(estateName(0)), "the oracle should list a deactivated host")

			got, err := s.Holders(context.Background(), "File", titles)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want))
		})

		It("Exports equals the oracle", func() {
			rows, err := s.read.Query(`
				SELECT h.certname, h.catalog_environment, b.body
				FROM host_resources hr JOIN hosts h ON h.id = hr.host_id
				JOIN bodies b ON b.id = hr.body_id JOIN refs r ON r.id = hr.ref_id
				WHERE b.exported = 1 AND h.deactivated_at IS NULL AND h.expired_at IS NULL
				ORDER BY h.certname, r.type, r.title`)
			Expect(err).NotTo(HaveOccurred())
			want := map[string]ExportDelta{}
			for rows.Next() {
				var certname, env, body string
				Expect(rows.Scan(&certname, &env, &body)).To(Succeed())
				r, err := wire.DecodeResourceBody([]byte(body))
				Expect(err).NotTo(HaveOccurred())
				d := want[certname]
				d.Certname, d.Environment = certname, env
				d.Upserts = append(d.Upserts, r)
				want[certname] = d
			}
			Expect(rows.Err()).To(Succeed())
			Expect(rows.Close()).To(Succeed())
			Expect(want).To(HaveLen(estateHosts-8-1), "the oracle should list every active host but node39")

			Expect(exports(GinkgoTB(), s)).To(Equal(want))
		})
	})

	It("a tag cursor whose body lost every holder continues at the next digest", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		for i := range 6 {
			replaceCat(t, s, catalog(estateName(i), t0, []wire.Resource{
				estateResource("File", "/shared", false, i%2, "web"),
				estateResource("File", "/own-"+estateName(i), false, i, "web"),
			}, nil))
		}
		f := ResourceFilter{Tag: "web"}
		first, err := s.Resources(context.Background(), f, nil, 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(first).To(HaveLen(1))
		next := first[0].SortKey
		lost := next[0]
		// Every holder of the cursor's body drops it.
		for i := range 6 {
			c := catalog(estateName(i), t0.Add(time.Minute), []wire.Resource{
				estateResource("File", "/shared", false, i%2, "web"),
				estateResource("File", "/own-"+estateName(i), false, i, "web"),
			}, nil)
			c.Resources = slices.DeleteFunc(c.Resources, func(r wire.Resource) bool {
				_, d := r.Body()
				return d == lost
			})
			replaceCat(t, s, c)
		}
		wantRest := slices.DeleteFunc(oracleResources(s, f), func(k ResourceKey) bool { return k.SortKey[0] <= lost })
		Expect(wantRest).NotTo(BeEmpty())

		got, err := s.Resources(context.Background(), f, next, 1000)
		Expect(err).NotTo(HaveOccurred(), "the body is still stored, held by no host")
		Expect(got).To(Equal(wantRest))

		Expect(s.Purge(context.Background(), testenv.Patience, time.Now(), 14*24*time.Hour, nil)).To(Succeed())
		var stored int
		Expect(s.read.QueryRow(`SELECT count(*) FROM bodies WHERE lower(hex(digest)) = ?`, lost).Scan(&stored)).To(Succeed())
		Expect(stored).To(BeZero(), "the purge's body sweep should have deleted the cursor's body")
		got, err = s.Resources(context.Background(), f, next, 1000)
		Expect(err).NotTo(HaveOccurred(), "the body is gone")
		Expect(got).To(Equal(wantRest))
	})

	DescribeTable("a refs cursor whose ref lost every holder continues at the next ref",
		func(f ResourceFilter) {
			t := GinkgoTB()
			s := openTest(t, t.TempDir())
			files := func(i int, gen time.Duration, keepA bool) wire.Catalog {
				rs := []wire.Resource{
					estateResource("File", "/b", false, i%2),
					estateResource("File", "/c-"+estateName(i), false, i),
				}
				if keepA {
					rs = append(rs, estateResource("File", "/a", false, i%2))
				}
				return catalog(estateName(i), t0.Add(gen), rs, nil)
			}
			for i := range 6 {
				replaceCat(t, s, files(i, 0, true))
			}
			first, err := s.Resources(context.Background(), f, nil, 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(first[0].Title).To(Equal("/a"))
			next := first[0].SortKey
			// Every holder of File[/a] drops it; its bodies and ref stay
			// until a purge.
			for i := range 6 {
				replaceCat(t, s, files(i, time.Minute, false))
			}
			want := oracleResources(s, f)
			Expect(want).NotTo(BeEmpty())
			Expect(want[0].Title).NotTo(Equal("/a"))
			got, err := s.Resources(context.Background(), f, next, 1000)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want))
		},
		Entry("type", ResourceFilter{Type: "File"}),
		Entry("no filter", ResourceFilter{}),
	)

	It("GC deletes exactly the bodies and refs with no holder", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		crossHostEstate(s)
		// Purge the deactivated hosts too: their rows go, and bodies only
		// they held become unheld.
		unheld := func() int {
			var n int
			Expect(s.read.QueryRow(`SELECT count(*) FROM bodies b
				WHERE NOT EXISTS (SELECT 1 FROM host_resources hr WHERE hr.body_id = b.id)`).Scan(&n)).To(Succeed())
			return n
		}
		Expect(unheld()).To(BeNumerically(">", 0), "the estate should leave bodies no host holds")
		// Fifteen days after t0 the deactivations (at t0 plus an hour) are
		// past the 14-day purge TTL; the expiries (at the wall clock) are not.
		Expect(s.Purge(context.Background(), testenv.Patience, t0.Add(15*24*time.Hour), 14*24*time.Hour, nil)).To(Succeed())
		var hosts int
		Expect(s.read.QueryRow(`SELECT count(*) FROM hosts`).Scan(&hosts)).To(Succeed())
		Expect(hosts).To(Equal(estateHosts-5), "the purge should delete the deactivated hosts")

		Expect(sortedIDs(s, `SELECT id FROM bodies`)).To(Equal(sortedIDs(s, `SELECT body_id FROM host_resources`)),
			"bodies left should be exactly those a host_resources row holds")
		Expect(sortedIDs(s, `SELECT id FROM refs`)).To(Equal(sortedIDs(s, `SELECT ref_id FROM bodies`)),
			"refs left should be exactly those a body names")
		var tagless int
		Expect(s.read.QueryRow(`SELECT count(*) FROM body_tags bt
			WHERE NOT EXISTS (SELECT 1 FROM bodies b WHERE b.digest = bt.digest)`).Scan(&tagless)).To(Succeed())
		Expect(tagless).To(BeZero(), "a deleted body's tags go with it")
		expectHoldersMatchRows(s)
	})

	Describe("query plans", Ordered, func() {
		var s *Store
		BeforeAll(func() {
			t := GinkgoTB()
			s = openTest(t, t.TempDir())
		})

		It("host_resources has no index but its primary key", func() {
			rows, err := s.read.Query(`SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'host_resources' AND sql IS NOT NULL`)
			Expect(err).NotTo(HaveOccurred())
			defer func() { Expect(rows.Close()).To(Succeed()) }()
			var names []string
			for rows.Next() {
				var n string
				Expect(rows.Scan(&n)).To(Succeed())
				names = append(names, n)
			}
			Expect(rows.Err()).To(Succeed())
			Expect(names).To(BeEmpty(), "an index on host_resources other than its key is ordered by body or ref across hosts")
		})

		DescribeTable("no query plan scans host_resources",
			func(query func() (string, []any)) {
				q, args := query()
				Expect(q).To(ContainSubstring("host_resources"))
				expectNoScan(s, q, args...)
			},
			Entry("HostTitles", func() (string, []any) { return hostTitlesQuery, []any{"a", "File"} }),
			Entry("Resource", func() (string, []any) { return resourceRowQuery, []any{"a", "File", "/x"} }),
			Entry("Resources of a host", func() (string, []any) {
				return resourcesQuery(ResourceFilter{Certname: "a"}, []string{"File", "/x"}, 10)
			}),
			Entry("Resources of a host by type", func() (string, []any) {
				return resourcesQuery(ResourceFilter{Certname: "a", Type: "File"}, []string{"/x"}, 10)
			}),
			Entry("Resources of a host by tag", func() (string, []any) {
				return resourcesQuery(ResourceFilter{Certname: "a", Tag: "web"}, []string{"File", "/x"}, 10)
			}),
			Entry("Resources of a host by type and title", func() (string, []any) {
				return resourcesQuery(ResourceFilter{Certname: "a", Type: "File", Title: "/x"}, []string{"/x"}, 10)
			}),
			Entry("Resources of a host by tag and type", func() (string, []any) {
				return resourcesQuery(ResourceFilter{Certname: "a", Tag: "web", Type: "File"}, []string{"/x"}, 10)
			}),
			Entry("HostExports", func() (string, []any) { return hostExportsQuery, []any{"a"} }),
			Entry("Purge's batch", func() (string, []any) { return purgeBatchQuery, []any{0} }),
			Entry("Purge's staging of the index", func() (string, []any) { return stagePurgeQuery, []any{0, "a"} }),
		)

		DescribeTable("cross-host queries read no host_resources and seek their index",
			func(query func() (string, []any), want []string) {
				q, args := query()
				Expect(q).NotTo(ContainSubstring("host_resources"))
				plan := queryPlan(GinkgoTB(), s, q, args...)
				for _, w := range want {
					Expect(plan).To(ContainSubstring(w), "plan lacks %q:\n%s", w, plan)
				}
				Expect(plan).NotTo(MatchRegexp(`SCAN (r|b|bt)\b`), "plan scans:\n%s", plan)
				Expect(plan).NotTo(ContainSubstring("TEMP B-TREE"), "plan sorts:\n%s", plan)
			},
			Entry("no filter", func() (string, []any) { return refsWalkQuery(ResourceFilter{}, []string{"File", "/x", "a"}) },
				[]string{"sqlite_autoindex_refs_1 ((type,title)>(?,?))", "bodies_by_ref (ref_id=?)"}),
			Entry("type", func() (string, []any) { return refsWalkQuery(ResourceFilter{Type: "File"}, []string{"/x", "a"}) },
				[]string{"sqlite_autoindex_refs_1 (type=? AND title>?)", "bodies_by_ref (ref_id=?)"}),
			Entry("type and title", func() (string, []any) {
				return refsWalkQuery(ResourceFilter{Type: "File", Title: "/x"}, []string{"a"})
			}, []string{"sqlite_autoindex_refs_1 (type=? AND title=?)", "bodies_by_ref (ref_id=?)"}),
			Entry("tag", func() (string, []any) { return tagWalkQuery(ResourceFilter{Tag: "web"}, []byte{1}) },
				[]string{"body_tags_by_tag (tag=? AND digest>?)", "sqlite_autoindex_bodies_1 (digest=?)", "INTEGER PRIMARY KEY (rowid=?)"}),
			Entry("tag and type", func() (string, []any) { return tagWalkQuery(ResourceFilter{Tag: "web", Type: "File"}, []byte{1}) },
				[]string{"body_tags_by_tag_type (tag=? AND type=? AND digest>?)"}),
			Entry("tag, type and title", func() (string, []any) {
				return tagWalkQuery(ResourceFilter{Tag: "web", Type: "File", Title: "/x"}, []byte{1})
			}, []string{"body_tags_by_tag_type (tag=? AND type=? AND digest>?)"}),
			Entry("Holders", func() (string, []any) { return holdersBodiesQuery(2), []any{"File", "/x", "/y"} },
				[]string{"sqlite_autoindex_refs_1 (type=? AND title=?)", "bodies_by_ref (ref_id=?)"}),
			Entry("the body sweep", func() (string, []any) { return gcBodiesQuery, []any{[]byte{}, 10} },
				[]string{"sqlite_autoindex_bodies_1 (digest>?)"}),
		)

		It("Exports reads only exported bodies, then hosts", func() {
			plan := queryPlan(GinkgoTB(), s, exportedBodiesQuery)
			// The partial index holds only the exported bodies.
			Expect(plan).To(ContainSubstring("SCAN b USING INDEX bodies_exported"), "plan does not read exported bodies alone:\n%s", plan)
			Expect(plan).NotTo(MatchRegexp(`(?m)^SCAN b$`), "plan scans bodies:\n%s", plan)
			Expect(exportedBodiesQuery).NotTo(ContainSubstring("host_resources"))
		})
	})

	Describe("while the holders index is unusable", func() {
		var s *Store
		var clock *fakeClock
		BeforeEach(func() {
			t := GinkgoTB()
			s = openTest(t, t.TempDir())
			clock = &fakeClock{t: time.Now()}
			s.now = clock.now
			crossHostEstate(s)
			// A host id the index cannot hold makes the rebuild after the
			// panicking update fail, so the index stays unusable.
			Expect(breakHolders(s)).To(Succeed())
			Expect(s.holders.unusable()).To(BeTrue())
		})

		DescribeTable("cross-host reads and the body sweep refuse",
			func(read func(s *Store) error) {
				Expect(read(s)).To(MatchError(ErrHoldersUnavailable))
			},
			Entry("Resources with no filter", func(s *Store) error {
				_, err := s.Resources(context.Background(), ResourceFilter{}, nil, 10)
				return err
			}),
			Entry("Resources by type and title", func(s *Store) error {
				_, err := s.Resources(context.Background(), ResourceFilter{Type: "Class", Title: "Base"}, nil, 10)
				return err
			}),
			Entry("Resources by tag", func(s *Store) error {
				_, err := s.Resources(context.Background(), ResourceFilter{Tag: "web"}, nil, 10)
				return err
			}),
			Entry("Holders", func(s *Store) error {
				_, err := s.Holders(context.Background(), "File", []string{"/etc/shared/f0"})
				return err
			}),
			Entry("Exports", func(s *Store) error {
				_, err := s.Exports(context.Background())
				return err
			}),
			Entry("Purge", func(s *Store) error {
				return s.Purge(context.Background(), testenv.Patience, time.Now(), 14*24*time.Hour, nil)
			}),
		)

		It("still answers a host's own reads", func() {
			keys, err := s.Resources(context.Background(), ResourceFilter{Certname: estateName(10), Type: "Class"}, nil, 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(keys).To(HaveLen(1))
		})

		It("answers again once a rebuild succeeds", func() {
			clock.advance(time.Second)
			err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				_, err := tx.ExecContext(ctx, `DELETE FROM hosts WHERE certname = 'huge.example'`)
				return nil, err
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(s.holders.unusable()).To(BeFalse())
			f := ResourceFilter{Tag: "web"}
			got, err := s.Resources(context.Background(), f, nil, 1000)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(oracleResources(s, f)))
		})
	})
})

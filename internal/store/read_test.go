package store

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// queryPlan returns EXPLAIN QUERY PLAN's detail lines for q, joined by
// newlines.
func queryPlan(t testing.TB, s *Store, q string, args ...any) string {
	t.Helper()
	rows, err := s.read.Query("EXPLAIN QUERY PLAN "+q, args...)
	Expect(err).NotTo(HaveOccurred())
	defer func() {
		err2 := rows.Close()
		Expect(err2).NotTo(HaveOccurred())
	}()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		err2 := rows.Scan(&id, &parent, &unused, &detail)
		Expect(err2).NotTo(HaveOccurred())
		plan = append(plan, detail)
	}
	err2 := rows.Err()
	Expect(err2).NotTo(HaveOccurred())
	return strings.Join(plan, "\n")
}

// checkResourcesPlan checks that resourcesQuery(f)'s plan, for a named
// host's rows, has every string in want, scans neither resources nor tags,
// and sorts only one host's rows. Plans across hosts are checked in
// crosshost_test.go.
func checkResourcesPlan(t testing.TB, s *Store, f ResourceFilter, want []string) {
	t.Helper()
	q, args := resourcesQuery(f, []string{"File", "/x"}[:f.SortKeyLen()], 10)
	all := queryPlan(t, s, q, args...)
	for _, w := range want {
		Expect(all).To(ContainSubstring(w), "plan lacks %q:\n%s", w, all)
	}
	for _, line := range strings.Split(all, "\n") {
		if strings.Contains(line, "TEMP B-TREE") {
			Expect(line).To(Equal("USE TEMP B-TREE FOR ORDER BY"), "plan sorts other than one host's rows:\n%s", all)
		}
	}
	Expect(all).NotTo(ContainSubstring("SCAN hr"), "plan sorts or scans:\n%s", all)
	Expect(all).NotTo(ContainSubstring("SCAN bt"), "plan sorts or scans:\n%s", all)
}

// withoutSortKeys checks each key's SortKey has f's length and returns the
// keys without it, to compare with expected keys.
func withoutSortKeys(t testing.TB, f ResourceFilter, keys []ResourceKey) []ResourceKey {
	t.Helper()
	var out []ResourceKey
	for _, k := range keys {
		Expect(len(k.SortKey)).To(BeEquivalentTo(f.SortKeyLen()), "%v: sort key %q, want %d strings", k, k.SortKey, f.SortKeyLen())
		k.SortKey = nil
		out = append(out, k)
	}
	return out
}

var (
	refA, refB, refC = wire.Ref{Type: "File", Title: "/a"}, wire.Ref{Type: "File", Title: "/b"}, wire.Ref{Type: "Service", Title: "c"}
	edgeAB           = edge(refA, refB, "before")
	edgeABNotify     = edge(refA, refB, "notifies")
	edgeBA           = edge(refB, refA, "before")
	edgeBC           = edge(refB, refC, "notifies")
)

var _ = Describe("read", func() {
	It("Host", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx := context.Background()

		_, found2, err2 := s.Host(ctx, "nobody")
		Expect(err2).NotTo(HaveOccurred(), "Host(unknown) = found %v, err %v; want not found", found2, err2)
		Expect(found2).To(BeFalse(), "Host(unknown) = found %v, err %v; want not found", found2, err2)

		before := time.Now().Add(-time.Second)
		replace(t, s, facts(t, "a", t0, `{"x":1}`))
		replaceCat(t, s, catalog("a", t0, nil, nil))
		h, found, err := s.Host(ctx, "a")
		Expect(err).NotTo(HaveOccurred(), "Host(a) = found %v, err %v", found, err)
		Expect(found).To(BeTrue(), "Host(a) = found %v, err %v", found, err)
		Expect(h.Certname).To(BeEquivalentTo("a"), "Host(a) = %+v", h)
		Expect(h.FactsEnvironment).To(BeEquivalentTo("production"), "Host(a) = %+v", h)
		Expect(h.CatalogEnvironment).To(BeEquivalentTo("production"), "Host(a) = %+v", h)
		Expect(h.FactsAt.Before(before)).To(BeFalse(), "Host(a) times = %v, %v; want recent UTC", h.FactsAt, h.CatalogAt)
		Expect(h.CatalogAt.Before(before)).To(BeFalse(), "Host(a) times = %v, %v; want recent UTC", h.FactsAt, h.CatalogAt)
		Expect(h.FactsAt.Location()).To(BeEquivalentTo(time.UTC), "Host(a) times = %v, %v; want recent UTC", h.FactsAt, h.CatalogAt)
		Expect(h.Active()).To(BeTrue(), "Host(a) should be active: %+v", h)
		Expect(h.DeactivatedAt.IsZero()).To(BeTrue(), "Host(a) should be active: %+v", h)
		Expect(h.ExpiredAt.IsZero()).To(BeTrue(), "Host(a) should be active: %+v", h)

		deactivate(t, s, "a", t0.Add(time.Hour))
		h, _, _ = s.Host(ctx, "a")
		Expect(h.Active()).To(BeFalse(), "after deactivate: %+v", h)
		Expect(h.DeactivatedAt.Equal(t0.Add(time.Hour))).To(BeTrue(), "after deactivate: %+v", h)
	})

	It("Active Hosts And Fact Values", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx := context.Background()

		replace(t, s, facts(t, "b", t0, `{"os":{"family":"RedHat","releases":[9,10]},"cores":4}`))
		replace(t, s, facts(t, "a", t0, `{"os":{"family":"Debian"},"osx":"no"}`))
		replaceCat(t, s, catalog("c", t0, nil, nil))
		replace(t, s, facts(t, "gone", t0, `{"os":"x"}`))
		deactivate(t, s, "gone", t0.Add(time.Hour))

		hosts, err := s.ActiveHosts(ctx)
		Expect(err).NotTo(HaveOccurred())
		var names []string
		for _, h := range hosts {
			names = append(names, h.Certname)
		}
		want2 := []string{"a", "b", "c"}
		Expect(names).To(Equal(want2), "ActiveHosts = %v, want %v", names, want2)

		vals, err := s.FactValues(ctx, "os")
		Expect(err).NotTo(HaveOccurred())
		got := map[string]string{}
		for k, v := range vals {
			got[k] = canon(t, v)
		}
		want := map[string]string{
			"a": `{"family":"Debian"}`,
			"b": `{"family":"RedHat","releases":[9,10]}`,
		}
		Expect(got).To(Equal(want), "FactValues(os) = %v, want %v", got, want)

		vals, err = s.FactValues(ctx, "cores")
		Expect(err).NotTo(HaveOccurred())
		Expect(vals).To(HaveLen(1), "FactValues(cores) = %v", vals)
		Expect(canon(t, vals["b"])).To(BeEquivalentTo("4"), "FactValues(cores) = %v", vals)

		vals, err = s.FactValues(ctx, "missing")
		Expect(err).NotTo(HaveOccurred(), "FactValues(missing) = %v, %v; want empty", vals, err)
		Expect(vals).To(BeEmpty(), "FactValues(missing) = %v, %v; want empty", vals, err)
	})

	It("Counts", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx := context.Background()
		got2, err2 := s.Counts(ctx)
		Expect(err2).NotTo(HaveOccurred(), "empty store Counts = %+v, %v", got2, err2)
		Expect(got2).To(BeEquivalentTo((Counts{})), "empty store Counts = %+v, %v", got2, err2)

		base := time.Now()
		day := 24 * time.Hour
		replaceCat(t, s, catalog("live", base, []wire.Resource{res(t, "File", "/a", false, `{}`), res(t, "File", "/b", false, `{}`)}, nil))
		replaceCat(t, s, catalog("silent", base.Add(-30*day), []wire.Resource{res(t, "File", "/a", false, `{}`)}, nil))
		replace(t, s, facts(t, "gone", base, `{"x":1}`))
		replace(t, s, facts(t, "both", base.Add(-30*day), `{"x":1}`))
		setLastSeen(t, s, "silent", base.Add(-8*day))
		setLastSeen(t, s, "both", base.Add(-8*day))
		expireAndPurge(t, s, base)
		deactivate(t, s, "gone", base.Add(time.Minute))
		// A host both expired and deactivated counts once, as deactivated.
		deactivate(t, s, "both", base.Add(time.Minute))

		got, err := s.Counts(ctx)
		Expect(err).NotTo(HaveOccurred())
		// Resources counts every stored resource row, inactive hosts' included.
		want := (Counts{Active: 1, Deactivated: 2, Expired: 1, Resources: 3})
		Expect(got).To(BeEquivalentTo(want), "Counts = %+v, want %+v", got, want)
	})

	It("Host Last Seen", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		before := time.Now().Add(-time.Second)
		replace(t, s, facts(t, "a", t0, `{"x":1}`))
		h, _, err := s.Host(context.Background(), "a")
		Expect(err).NotTo(HaveOccurred(), "LastSeen = %v, %v; want recent UTC", h.LastSeen, err)
		Expect(h.LastSeen.Before(before)).To(BeFalse(), "LastSeen = %v, %v; want recent UTC", h.LastSeen, err)
		Expect(h.LastSeen.Location()).To(BeEquivalentTo(time.UTC), "LastSeen = %v, %v; want recent UTC", h.LastSeen, err)
	})

	It("Active Certnames", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx := context.Background()
		for _, c := range []string{"d", "b", "a", "c"} {
			replace(t, s, facts(t, c, t0, `{"x":1}`))
		}
		deactivate(t, s, "c", t0.Add(time.Hour))
		tests := []struct {
			after string
			limit int
			want  []string
		}{
			{"", 10, []string{"a", "b", "d"}},
			{"", 2, []string{"a", "b"}},
			{"b", 2, []string{"d"}},
			{"d", 2, nil},
		}
		for _, tt := range tests {
			got, err := s.ActiveCertnames(ctx, tt.after, tt.limit)
			Expect(err).NotTo(HaveOccurred(), "ActiveCertnames(%q, %d) = %v, %v; want %v", tt.after, tt.limit, got, err, tt.want)
			Expect(got).To(Equal(tt.want), "ActiveCertnames(%q, %d) = %v, %v; want %v", tt.after, tt.limit, got, err, tt.want)
		}
	})

	It("Inactive Certnames", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx := context.Background()
		const ttl = 24 * time.Hour
		for _, c := range []string{"f", "e", "d", "c", "b", "a"} {
			replace(t, s, facts(t, c, t0, `{"x":1}`))
		}
		// b and d are deactivated before the sweep expires the others, f after
		// it expired: all three are deactivated, not expired.
		deactivate(t, s, "d", t0.Add(time.Hour))
		deactivate(t, s, "b", t0.Add(time.Hour))
		Expect(s.Expire(ctx, time.Now().Add(testenv.Patience), time.Now().Add(2*ttl), ttl, func([]string) {})).To(Succeed())
		deactivate(t, s, "f", t0.Add(time.Hour))
		replace(t, s, facts(t, "g", t0, `{"x":1}`))
		tests := []struct {
			expired bool
			after   string
			limit   int
			want    []string
		}{
			{false, "", 10, []string{"b", "d", "f"}},
			{false, "b", 1, []string{"d"}},
			{false, "f", 1, nil},
			{true, "", 10, []string{"a", "c", "e"}},
			{true, "a", 1, []string{"c"}},
			{true, "e", 1, nil},
		}
		for _, tt := range tests {
			got, err := s.InactiveCertnames(ctx, tt.expired, tt.after, tt.limit)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(tt.want), "InactiveCertnames(%t, %q, %d)", tt.expired, tt.after, tt.limit)
		}
		// A page is an ordered walk from the cursor, without a sort.
		for _, q := range []string{deactivatedCertnamesQuery, expiredCertnamesQuery} {
			plan := queryPlan(t, s, q, "a", 1)
			Expect(plan).To(ContainSubstring("USING INDEX sqlite_autoindex_hosts_1 (certname>?)"))
			Expect(plan).NotTo(ContainSubstring("TEMP B-TREE"))
		}
	})

	// A cursor is the client's, and so is a title: neither is repeated whole.
	DescribeTable("clips what a refused tag cursor's error quotes",
		func(tamper func(after []string)) {
			t := GinkgoTB()
			s := openTest(t, t.TempDir())
			r := res(t, "File", "/"+strings.Repeat("s", 10<<10), false, `{}`)
			r.Tags = []string{"web"}
			replaceCat(t, s, catalog("a", t0, []wire.Resource{r}, nil))
			f := ResourceFilter{Tag: "web"}
			page, err := s.Resources(context.Background(), f, nil, 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(page).To(HaveLen(1))
			after := slices.Clone(page[0].SortKey)
			tamper(after)
			_, err = s.Resources(context.Background(), f, after, 1)
			Expect(err).To(MatchError(ErrBadSortKey))
			Expect(len(err.Error())).To(BeNumerically("<", 4<<10), "%.200s", err)
		},
		Entry("the stored title", func(after []string) { after[3] = "/other" }),
		Entry("the cursor's title", func(after []string) { after[3] = strings.Repeat("c", 10<<10) }),
		Entry("the cursor's digest", func(after []string) { after[0] = strings.Repeat("z", 10<<10) }),
	)

	Describe("Hosts By Fact", Ordered, func() {
		var s *Store
		BeforeAll(func() {
			t := GinkgoTB()
			s = openTest(t, t.TempDir())
			replace(t, s, facts(t, "a", t0, `{"os":{"family":"RedHat","releases":[9,10]},"cores":4,"empty":{}}`))
			replace(t, s, facts(t, "b", t0, `{"os":{"family":"RedHat","releases":[9]},"cores":"4","empty":[]}`))
			replace(t, s, facts(t, "c", t0, `{"os":{"family":"Debian"},"cores":4}`))
			replace(t, s, facts(t, "gone", t0, `{"os":{"family":"RedHat"}}`))
			deactivate(t, s, "gone", t0.Add(time.Hour))
		})

		DescribeTable("lookup",
			func(path []any, value, after string, limit int, want []string) {
				t := GinkgoTB()
				got, err := s.HostsByFact(context.Background(), path, decodeValues(t, `{"v":`+value+`}`)["v"], after, limit)
				Expect(err).NotTo(HaveOccurred(), "HostsByFact = %v, %v; want %v", got, err, want)
				Expect(got).To(Equal(want), "HostsByFact = %v, %v; want %v", got, err, want)
			},
			Entry("string leaf", []any{"os", "family"}, `"RedHat"`, "", 10, []string{"a", "b"}),
			Entry("paged", []any{"os", "family"}, `"RedHat"`, "a", 10, []string{"b"}),
			Entry("limited", []any{"os", "family"}, `"RedHat"`, "", 1, []string{"a"}),
			Entry("number is not string", []any{"cores"}, `4`, "", 10, []string{"a", "c"}),
			Entry("string is not number", []any{"cores"}, `"4"`, "", 10, []string{"b"}),
			Entry("array index", []any{"os", "releases", 1}, `10`, "", 10, []string{"a"}),
			Entry("compound array", []any{"os", "releases"}, `[9]`, "", 10, []string{"b"}),
			Entry("compound object", []any{"os"}, `{"family":"Debian"}`, "", 10, []string{"c"}),
			Entry("compound paged", []any{"os", "releases"}, `[9,10]`, "a", 10, nil),
			Entry("empty object", []any{"empty"}, `{}`, "", 10, []string{"a"}),
			Entry("empty array", []any{"empty"}, `[]`, "", 10, []string{"b"}),
			Entry("no match", []any{"os", "family"}, `"Windows"`, "", 10, nil),
			Entry("object vs leaf", []any{"os"}, `"RedHat"`, "", 10, nil),
		)
	})

	Describe("Resources Query", Ordered, func() {
		var s *Store
		ctx := context.Background()
		BeforeAll(func() {
			t := GinkgoTB()
			s = openTest(t, t.TempDir())
			tagged := func(typ, title string, tags ...string) wire.Resource {
				r := res(t, typ, title, false, `{}`)
				r.Tags = tags
				return r
			}
			replaceCat(t, s, catalog("a", t0, []wire.Resource{tagged("File", "/x", "web"), tagged("File", "/y", "db"), tagged("Class", "Main", "web")}, nil))
			replaceCat(t, s, catalog("b", t0, []wire.Resource{tagged("File", "/x", "db"), tagged("Service", "app", "web")}, nil))
			replaceCat(t, s, catalog("gone", t0, []wire.Resource{tagged("File", "/x", "web")}, nil))
			deactivate(t, s, "gone", t0.Add(time.Hour))
		})

		key := func(c, typ, title string) ResourceKey {
			return ResourceKey{Certname: c, Ref: wire.Ref{Type: typ, Title: title}}
		}
		// ordered is false where tag searches across hosts come in body-digest order.
		DescribeTable("lookup",
			func(f ResourceFilter, keyLen int, want []ResourceKey, ordered bool) {
				t := GinkgoTB()
				n := f.SortKeyLen()
				Expect(n).To(BeEquivalentTo(keyLen), "SortKeyLen = %d, want %d", n, keyLen)
				all, err := s.Resources(ctx, f, nil, 10)
				Expect(err).NotTo(HaveOccurred(), "Resources = %v, %v", all, err)
				all = withoutSortKeys(t, f, all)
				// Page through one at a time: same rows, same order, no gaps.
				var paged []ResourceKey
				var after []string
				for i := 0; ; i++ {
					page, err := s.Resources(ctx, f, after, 1)
					Expect(err).NotTo(HaveOccurred(), "page %d: %v, %v", i, page, err)
					Expect(i).To(BeNumerically("<=", len(all)), "page %d: %v, %v", i, page, err)
					if len(page) == 0 {
						break
					}
					Expect(page).To(HaveLen(1), "page %d", i)
					after = page[0].SortKey
					Expect(after).To(HaveLen(keyLen), "page %d: sort key %q", i, after)
					paged = append(paged, withoutSortKeys(t, f, page)...)
				}
				Expect(paged).To(Equal(all), "paged %v, all at once %v", paged, all)
				got := slices.Clone(all)
				if !ordered {
					slices.SortFunc(got, func(x, y ResourceKey) int {
						return strings.Compare(x.Certname+"\x00"+x.Type+"\x00"+x.Title, y.Certname+"\x00"+y.Type+"\x00"+y.Title)
					})
				}
				Expect(got).To(Equal(want), "Resources = %v, want %v", got, want)
			},
			Entry("host all", ResourceFilter{Certname: "a"}, 2,
				[]ResourceKey{key("a", "Class", "Main"), key("a", "File", "/x"), key("a", "File", "/y")}, true),
			Entry("host type", ResourceFilter{Certname: "a", Type: "File"}, 1, []ResourceKey{key("a", "File", "/x"), key("a", "File", "/y")}, true),
			Entry("host tag", ResourceFilter{Certname: "a", Tag: "web"}, 2,
				[]ResourceKey{key("a", "Class", "Main"), key("a", "File", "/x")}, true),
			Entry("host type and tag", ResourceFilter{Certname: "a", Type: "File", Tag: "web"}, 1, []ResourceKey{key("a", "File", "/x")}, true),
			Entry("inactive host still listed by name", ResourceFilter{Certname: "gone"}, 2, []ResourceKey{key("gone", "File", "/x")}, true),
			Entry("global type title", ResourceFilter{Type: "File", Title: "/x"}, 1,
				[]ResourceKey{key("a", "File", "/x"), key("b", "File", "/x")}, true),
			Entry("global type", ResourceFilter{Type: "File"}, 2,
				[]ResourceKey{key("a", "File", "/x"), key("b", "File", "/x"), key("a", "File", "/y")}, true),
			Entry("global tag", ResourceFilter{Tag: "web"}, 4,
				[]ResourceKey{key("a", "Class", "Main"), key("a", "File", "/x"), key("b", "Service", "app")}, false),
			Entry("global tag and type", ResourceFilter{Type: "File", Tag: "db"}, 4,
				[]ResourceKey{key("a", "File", "/y"), key("b", "File", "/x")}, false),
			Entry("global tag no match", ResourceFilter{Tag: "nope"}, 4, nil, true),
			Entry("none", ResourceFilter{Type: "Nope"}, 2, nil, true),
		)

		It("pages a tag search across hosts by body digest, given as hex", func() {
			page, err := s.Resources(ctx, ResourceFilter{Tag: "web"}, nil, 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(page).To(HaveLen(1))
			next := page[0].SortKey
			Expect(next).To(HaveLen(4), "tag page next = %q, %v; want a 64-character hex digest first", next, err)
			Expect(next[0]).To(HaveLen(64), "tag page next = %q, %v; want a 64-character hex digest first", next, err)
			_, err = hex.DecodeString(next[0])
			Expect(err).NotTo(HaveOccurred(), "tag page next digest %q", next[0])
		})

		DescribeTable("refuses a malformed sort key",
			func(f ResourceFilter, after []string) {
				_, err := s.Resources(ctx, f, after, 10)
				Expect(err).To(MatchError(ErrBadSortKey), "Resources(%+v, after %q)", f, after)
			},
			Entry("key of the wrong length", ResourceFilter{Type: "File"}, []string{"x"}),
			Entry("tag key with a non-hex digest", ResourceFilter{Tag: "web"}, []string{"zz", "a", "File", "/x"}),
			Entry("tag key with a short digest", ResourceFilter{Tag: "web"}, []string{"abcd", "a", "File", "/x"}),
		)
	})

	// Pins that a tag search across hosts, paged one row at a time, returns
	// exactly the unpaged rows in the same order when many hosts share a body, so
	// pages start inside a body as well as past it.
	Describe("Tag Paging Within Shared Body", Ordered, func() {
		var (
			s                 *Store
			wantTag, wantFile []ResourceKey
		)
		ctx := context.Background()
		BeforeAll(func() {
			t := GinkgoTB()
			s = openTest(t, t.TempDir())
			tagged := func(typ, title string) wire.Resource {
				r := res(t, typ, title, false, `{}`)
				r.Tags = []string{"web"}
				return r
			}
			key := func(c, typ, title string) ResourceKey {
				return ResourceKey{Certname: c, Ref: wire.Ref{Type: typ, Title: title}}
			}
			for i := range 12 {
				c := fmt.Sprintf("h%02d", i)
				rs := []wire.Resource{tagged("File", "/shared"), tagged("File", "/own-"+c), res(t, "File", "/untagged", false, `{}`)}
				wantTag = append(wantTag, key(c, "File", "/shared"), key(c, "File", "/own-"+c))
				wantFile = append(wantFile, key(c, "File", "/shared"), key(c, "File", "/own-"+c))
				if i%2 == 0 {
					rs = append(rs, tagged("Service", "app"))
					wantTag = append(wantTag, key(c, "Service", "app"))
				}
				replaceCat(t, s, catalog(c, t0, rs, nil))
			}
			replaceCat(t, s, catalog("zz-gone", t0, []wire.Resource{tagged("File", "/shared"), tagged("Service", "app")}, nil))
			deactivate(t, s, "zz-gone", t0.Add(time.Hour))
		})

		byKey := func(x, y ResourceKey) int {
			return strings.Compare(x.Certname+"\x00"+x.Type+"\x00"+x.Title, y.Certname+"\x00"+y.Type+"\x00"+y.Title)
		}
		DescribeTable("pages exactly the unpaged rows",
			func(f ResourceFilter, wantRows func() []ResourceKey) {
				t := GinkgoTB()
				all, err := s.Resources(ctx, f, nil, 1000)
				Expect(err).NotTo(HaveOccurred(), "Resources = %v, %v", all, err)
				all = withoutSortKeys(t, f, all)
				got := slices.SortedFunc(slices.Values(all), byKey)
				want := slices.SortedFunc(slices.Values(wantRows()), byKey)
				Expect(got).To(Equal(want), "unpaged = %v, want %v", got, want)
				var paged []ResourceKey
				var after []string
				for i := 0; ; i++ {
					page, err := s.Resources(ctx, f, after, 1)
					Expect(err).NotTo(HaveOccurred(), "page %d after %q: %v, %v", i, after, page, err)
					Expect(i).To(BeNumerically("<=", len(all)), "page %d after %q: %v, %v", i, after, page, err)
					if len(page) == 0 {
						break
					}
					paged = append(paged, withoutSortKeys(t, f, page)...)
					n := page[len(page)-1].SortKey
					Expect(after != nil && slices.Compare(n, after) <= 0).To(BeFalse(), "page %d: sort key %q does not sort after %q", i, n, after)
					after = n
				}
				Expect(paged).To(Equal(all), "paged %v, all at once %v", paged, all)
			},
			Entry("tag", ResourceFilter{Tag: "web"}, func() []ResourceKey { return wantTag }),
			Entry("tag and type", ResourceFilter{Tag: "web", Type: "File"}, func() []ResourceKey { return wantFile }),
			Entry("tag, type and title", ResourceFilter{Tag: "web", Type: "File", Title: "/shared"}, func() []ResourceKey {
				return slices.DeleteFunc(slices.Clone(wantFile), func(k ResourceKey) bool { return k.Title != "/shared" })
			}),
		)
	})

	// Pins that a host's rows are read by the host_resources primary key, with a
	// tag checked per row.
	Describe("Resources Query Plans", Ordered, func() {
		var s *Store
		BeforeAll(func() {
			t := GinkgoTB()
			s = openTest(t, t.TempDir())
		})

		DescribeTable("seeks an index",
			func(f ResourceFilter, want []string) {
				checkResourcesPlan(GinkgoTB(), s, f, want)
			},
			Entry("host", ResourceFilter{Certname: "a"}, []string{"(certname=?)", "hr USING PRIMARY KEY (host_id=?)"}),
			Entry("host type", ResourceFilter{Certname: "a", Type: "File"}, []string{"(certname=?)", "hr USING PRIMARY KEY (host_id=?)"}),
			Entry("host tag", ResourceFilter{Certname: "a", Tag: "x"}, []string{"(certname=?)", "hr USING PRIMARY KEY (host_id=?)", "SEARCH bt USING", "(tag=? AND digest=?)"}),
			Entry("host tag and type", ResourceFilter{Certname: "a", Tag: "x", Type: "File"}, []string{"(certname=?)", "hr USING PRIMARY KEY (host_id=?)", "SEARCH bt USING", "(tag=? AND digest=?)"}),
		)
	})

	// Pins that edge reads find a host's edges through the edges primary key or
	// edges_by_target and name their ends through refs' integer key. Only a
	// resource's edges, which a response lists, are sorted; a host's edges feed
	// walks, which do not need them in order.
	Describe("Edge Query Plans Seek", Ordered, func() {
		var s *Store
		BeforeAll(func() {
			t := GinkgoTB()
			s = openTest(t, t.TempDir())
		})

		DescribeTable("seeks without scanning or sorting",
			func(query string, args []any, want []string) {
				t := GinkgoTB()
				all := queryPlan(t, s, query, args...)
				for _, w := range append(want, "SEARCH src USING INTEGER PRIMARY KEY (rowid=?)", "SEARCH dst USING INTEGER PRIMARY KEY (rowid=?)") {
					Expect(all).To(ContainSubstring(w), "plan lacks %q:\n%s", w, all)
				}
				Expect(all).NotTo(ContainSubstring("SCAN e"), "plan scans:\n%s", all)
				Expect(all).NotTo(ContainSubstring("SCAN src"), "plan scans:\n%s", all)
				Expect(all).NotTo(ContainSubstring("SCAN dst"), "plan scans:\n%s", all)
				Expect(all).NotTo(ContainSubstring("SCAN h"), "plan scans:\n%s", all)
				Expect(query == hostEdgesQuery && strings.Contains(all, "TEMP B-TREE")).To(BeFalse(), "walk query sorts:\n%s", all)
			},
			Entry("one resource", resourceEdgesQuery, []any{1, 2}, []string{
				"SEARCH e USING PRIMARY KEY (host_id=? AND source_id=?)",
				"SEARCH e USING COVERING INDEX edges_by_target (host_id=? AND target_id=?)",
			}),
			Entry("one host", hostEdgesQuery, []any{"a"}, []string{
				"SEARCH h USING COVERING INDEX sqlite_autoindex_hosts_1 (certname=?)",
				// Either index of edges starts with host_id; SQLite picks.
				"SEARCH e USING", "(host_id=?)",
			}),
		)
	})

	It("Body Tags", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx := context.Background()
		tags := func() []string {
			got, err := s.readStrings(ctx, `SELECT lower(hex(digest)) || ' ' || tag || ' ' || type FROM body_tags ORDER BY 1`)
			Expect(err).NotTo(HaveOccurred())
			return got
		}
		r := res(t, "File", "/x", false, `{}`)
		r.Tags = []string{"a", "b"}
		replaceCat(t, s, catalog("h1", t0, []wire.Resource{r}, nil))
		replaceCat(t, s, catalog("h2", t0, []wire.Resource{r}, nil))
		d := r.BodyDigest()
		got2, want2 := tags(), []string{d + " a File", d + " b File"}
		Expect(got2).To(Equal(want2), "body_tags = %v, want %v", got2, want2)
		// Once no host references the body, purge's body GC removes its tags.
		replaceCat(t, s, catalog("h1", t0.Add(time.Minute), nil, nil))
		replaceCat(t, s, catalog("h2", t0.Add(time.Minute), nil, nil))
		Expect(s.Purge(ctx, testenv.Patience, time.Now(), time.Hour, nil)).To(Succeed())
		got := tags()
		Expect(got).To(BeEmpty(), "body_tags after GC = %v", got)
	})

	It("Resource And Edges", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx := context.Background()
		a, b, c := wire.Ref{Type: "File", Title: "/a"}, wire.Ref{Type: "File", Title: "/b"}, wire.Ref{Type: "Service", Title: "c"}
		es := []wire.Edge{edge(a, b, "before"), edge(b, c, "notifies"), edge(c, a, "required-by")}
		replaceCat(t, s, catalog("h", t0, []wire.Resource{res(t, "File", "/a", false, `{"mode":"0644"}`), res(t, "File", "/b", true, `{}`), res(t, "Service", "c", false, `{}`)}, es))

		r, edges, found, err := s.Resource(ctx, "h", a)
		Expect(err).NotTo(HaveOccurred(), "Resource = found %v, %v", found, err)
		Expect(found).To(BeTrue(), "Resource = found %v, %v", found, err)
		Expect(r.Ref()).To(BeEquivalentTo(a), "Resource = %+v", r)
		Expect(r.Line).To(BeEquivalentTo(7), "Resource = %+v", r)
		Expect(paramText(r.Parameters)).To(BeEquivalentTo(`{"mode":"0644"}`), "Resource = %+v", r)
		want := []wire.Edge{edge(a, b, "before"), edge(c, a, "required-by")}
		Expect(edges).To(Equal(want), "Resource edges = %v, want %v", edges, want)
		for _, miss := range []struct {
			certname string
			ref      wire.Ref
		}{{"h", wire.Ref{Type: "File", Title: "/z"}}, {"nobody", a}} {
			_, _, found2, err2 := s.Resource(ctx, miss.certname, miss.ref)
			Expect(err2).NotTo(HaveOccurred(), "Resource(%s, %v) = found %v, %v", miss.certname, miss.ref, found2, err2)
			Expect(found2).To(BeFalse(), "Resource(%s, %v) = found %v, %v", miss.certname, miss.ref, found2, err2)
		}

		all, err := s.Edges(ctx, "h")
		Expect(err).NotTo(HaveOccurred(), "Edges = %v, %v", all, err)
		Expect(all).To(HaveLen(3), "Edges = %v, %v", all, err)

		ex, err := s.HostExports(ctx, "h")
		Expect(err).NotTo(HaveOccurred(), "HostExports = %v, %v", ex, err)
		Expect(ex).To(HaveLen(1), "HostExports = %v, %v", ex, err)
		Expect(ex[0].Ref()).To(BeEquivalentTo(b), "HostExports = %v, %v", ex, err)
		deactivate(t, s, "h", t0.Add(time.Hour))
		ex2, err2 := s.HostExports(ctx, "h")
		Expect(err2).NotTo(HaveOccurred(), "HostExports after deactivate = %v, %v; want none", ex2, err2)
		Expect(ex2).To(BeEmpty(), "HostExports after deactivate = %v, %v; want none", ex2, err2)
	})

	// Resource sorts edges between the same two resources by relationship
	// name, as schema 5 did; the stored codes (contains=1 < before=2) order
	// them the other way round.
	DescribeTable("Resource orders edges between two resources by relationship name",
		func(rels ...string) {
			t := GinkgoTB()
			s := openTest(t, t.TempDir())
			a, b := wire.Ref{Type: "File", Title: "/a"}, wire.Ref{Type: "File", Title: "/b"}
			var es []wire.Edge
			for _, rel := range rels {
				es = append(es, edge(a, b, rel))
			}
			replaceCat(t, s, catalog("h", t0, []wire.Resource{res(t, "File", "/a", false, `{}`), res(t, "File", "/b", false, `{}`)}, es))
			_, edges, found, err := s.Resource(context.Background(), "h", a)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(edges).To(Equal([]wire.Edge{edge(a, b, "before"), edge(a, b, "contains")}))
		},
		Entry("stored in code order", "contains", "before"),
		Entry("stored in name order", "before", "contains"),
	)

	// Edges is a set: duplicates in a catalog are stored once, an edge differing
	// in direction or relationship is distinct, and a replacement leaves exactly
	// the new set. Order is unspecified, so the results are compared as sets.
	DescribeTable("Edges Are A Set", func(first, second []wire.Edge, want []wire.Edge) {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx := context.Background()
		rs := []wire.Resource{res(t, "File", "/a", false, `{}`), res(t, "File", "/b", false, `{}`), res(t, "Service", "c", false, `{}`)}
		replaceCat(t, s, catalog("h", t0, rs, first))
		if second != nil {
			replaceCat(t, s, catalog("h", t0.Add(time.Hour), rs, second))
		}
		got, err := s.Edges(ctx, "h")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(ConsistOf(want))
	},
		Entry("duplicates stored once", []wire.Edge{edgeAB, edgeAB, edgeBC, edgeAB}, nil, []wire.Edge{edgeAB, edgeBC}),
		Entry("direction and relationship make edges distinct", []wire.Edge{edgeAB, edgeBA, edgeABNotify}, nil, []wire.Edge{edgeAB, edgeBA, edgeABNotify}),
		Entry("replacement leaves the new set", []wire.Edge{edgeAB, edgeBC}, []wire.Edge{edgeBC, edgeBA, edgeBA}, []wire.Edge{edgeBC, edgeBA}),
		Entry("replacement with no edges clears them", []wire.Edge{edgeAB, edgeBC}, []wire.Edge{}, []wire.Edge{}),
	)

	// Checks that Counts' Resources, kept in memory and adjusted by each commit,
	// equals count(*) over host_resources after every kind of write and across a
	// reopen.
	It("Resource Count Incremental", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		s := openTest(t, dir)
		ctx := context.Background()
		check := func(s *Store, step string, want int) {
			t.Helper()
			var rows int
			Expect(s.read.QueryRowContext(ctx, `SELECT count(*) FROM host_resources`).Scan(&rows)).To(Succeed())
			got, err := s.Counts(ctx)
			Expect(err).NotTo(HaveOccurred())
			n := s.ResourceCount()
			Expect(got.Resources).To(BeEquivalentTo(rows), "%s: Counts.Resources = %d, ResourceCount = %d, count(*) = %d, want %d", step, got.Resources, n, rows, want)
			Expect(n).To(BeEquivalentTo(int64(rows)), "%s: Counts.Resources = %d, ResourceCount = %d, count(*) = %d, want %d", step, got.Resources, n, rows, want)
			Expect(rows).To(BeEquivalentTo(want), "%s: Counts.Resources = %d, ResourceCount = %d, count(*) = %d, want %d", step, got.Resources, n, rows, want)
		}
		base := time.Now()
		day := 24 * time.Hour
		a, b, c := res(t, "File", "/a", false, `{}`), res(t, "File", "/b", false, `{}`), res(t, "File", "/c", true, `{}`)
		b2 := res(t, "File", "/b", false, `{"mode":"0600"}`)

		check(s, "empty", 0)
		replaceCat(t, s, catalog("h1", base, []wire.Resource{a, b}, nil))
		check(s, "added", 2)
		replaceCat(t, s, catalog("h1", base.Add(time.Minute), []wire.Resource{b2, c}, nil))
		check(s, "changed, removed and added", 2)
		replaceCat(t, s, catalog("h1", base.Add(2*time.Minute), []wire.Resource{b2, c}, nil))
		check(s, "unchanged", 2)
		replaceCat(t, s, catalog("h1", base.Add(-time.Hour), []wire.Resource{a}, nil))
		check(s, "older catalog ignored", 2)
		replaceCat(t, s, catalog("h2", base.Add(-30*day), []wire.Resource{a, b, c}, nil))
		check(s, "second host", 5)
		// A write that does not commit leaves the count alone.
		_, err2 := s.ReplaceCatalog(ctx, time.Now().Add(-time.Second), catalog("h3", base, []wire.Resource{a}, nil), nil, nil)
		Expect(err2).To(HaveOccurred(), "ReplaceCatalog past its deadline succeeded")
		check(s, "uncommitted", 5)
		replaceCat(t, s, catalog("h1", base.Add(3*time.Minute), nil, nil))
		check(s, "emptied catalog", 3)
		replaceCat(t, s, catalog("h1", base.Add(4*time.Minute), []wire.Resource{a}, nil))
		setLastSeen(t, s, "h2", base.Add(-30*day))
		expireAndPurge(t, s, base)             // h2 expires
		expireAndPurge(t, s, base.Add(15*day)) // and is purged with its 3 resources
		check(s, "purged", 1)

		Expect(s.Close()).To(Succeed())
		s = openTest(t, dir)
		check(s, "reopened", 1)
	})

	// Checks the stored-row lookups the /v1 metagraph uses to keep a host's rows
	// from being shadowed by its records' members.
	It("Host Titles And Holders", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		ctx := context.Background()
		replaceCat(t, s, catalog("a", t0, []wire.Resource{res(t, "Sshkey", "x", false, `{}`), res(t, "Sshkey", "y", false, `{}`), res(t, "File", "/f", false, `{}`)}, nil))
		replaceCat(t, s, catalog("b", t0, []wire.Resource{res(t, "Sshkey", "x", false, `{}`)}, nil))
		replaceCat(t, s, catalog("c", t0, []wire.Resource{res(t, "Sshkey", "x", false, `{}`)}, nil))
		deactivate(t, s, "c", t0.Add(time.Hour))
		titles, err := s.HostTitles(ctx, "a", "Sshkey")
		Expect(err).NotTo(HaveOccurred(), "HostTitles(a, Sshkey) = %v, %v", titles, err)
		Expect(titles).To(Equal([]string{"x", "y"}), "HostTitles(a, Sshkey) = %v, %v", titles, err)
		none2, err2 := s.HostTitles(ctx, "nobody", "Sshkey")
		Expect(err2).NotTo(HaveOccurred(), "HostTitles(nobody) = %v, %v", none2, err2)
		Expect(none2).To(BeEmpty(), "HostTitles(nobody) = %v, %v", none2, err2)
		holders, err := s.Holders(ctx, "Sshkey", []string{"x", "y", "z"})
		want := map[string][]string{"x": {"a", "b", "c"}, "y": {"a"}}
		Expect(err).NotTo(HaveOccurred(), "Holders(Sshkey, x y z) = %v, %v; want %v: every host storing each, whatever its state", holders, err, want)
		Expect(holders).To(Equal(want), "Holders(Sshkey, x y z) = %v, %v; want %v: every host storing each, whatever its state", holders, err, want)
		none, err3 := s.Holders(ctx, "Sshkey", nil)
		Expect(err3).NotTo(HaveOccurred(), "Holders of no titles = %v, %v", none, err3)
		Expect(none).To(BeEmpty(), "Holders of no titles = %v, %v", none, err3)
	})

	// Holders takes any number of titles, more than SQLite binds in one
	// statement, so it must not bind them all at once.
	It("Holders Many Titles", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replaceCat(t, s, catalog("a", t0, []wire.Resource{res(t, "Sshkey", "t00000", false, `{}`), res(t, "Sshkey", "t32999", false, `{}`)}, nil))
		replaceCat(t, s, catalog("b", t0, []wire.Resource{res(t, "Sshkey", "t32999", false, `{}`)}, nil))
		titles := make([]string, 33000)
		for i := range titles {
			titles[i] = fmt.Sprintf("t%05d", i)
		}
		got, err := s.Holders(context.Background(), "Sshkey", titles)
		want := map[string][]string{"t00000": {"a"}, "t32999": {"a", "b"}}
		Expect(err).NotTo(HaveOccurred(), "Holders of 33,000 titles = %v, %v; want %v", got, err, want)
		Expect(got).To(Equal(want), "Holders of 33,000 titles = %v, %v; want %v", got, err, want)
	})

	// A title given more than once, in different chunks of inListChunk titles,
	// still lists each holder once.
	It("Holders Repeated Titles", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		replaceCat(t, s, catalog("a", t0, []wire.Resource{res(t, "Sshkey", "x", false, `{}`)}, nil))
		titles := []string{"x"}
		for i := range inListChunk {
			titles = append(titles, fmt.Sprint("filler", i))
		}
		titles = append(titles, "x", "x")
		got, err := s.Holders(context.Background(), "Sshkey", titles)
		want := map[string][]string{"x": {"a"}}
		Expect(err).NotTo(HaveOccurred(), "Holders(x, fillers, x, x) = %v, %v; want %v", got, err, want)
		Expect(got).To(Equal(want), "Holders(x, fillers, x, x) = %v, %v; want %v", got, err, want)
	})
})

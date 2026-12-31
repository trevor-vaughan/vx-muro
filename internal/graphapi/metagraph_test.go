package graphapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// collector stores a catalog for certname that collects every other host's
// Sshkey as Puppet would: Class[main] contains File[/x] and each copy, and
// each copy is before File[/x]. extra is added to the catalog as is.
func (e *env) collector(certname string, minute int, extra []wire.Resource, copies ...wire.Resource) {
	GinkgoHelper()
	main, file := ref("Class", "main"), ref("File", "/x")
	rs := append([]wire.Resource{rsrc("Class", "main", false, "class"), rsrc("File", "/x", false, "file")}, extra...)
	es := []wire.Edge{{Source: main, Target: file, Relationship: "contains"}}
	for _, r := range extra {
		es = append(es, wire.Edge{Source: main, Target: r.Ref(), Relationship: "contains"})
	}
	for _, c := range copies {
		rs = append(rs, c)
		es = append(es, wire.Edge{Source: main, Target: c.Ref(), Relationship: "contains"},
			wire.Edge{Source: c.Ref(), Target: file, Relationship: "before"})
	}
	e.catalogAt(certname, t0.Add(time.Duration(minute)*time.Minute), rs, es, query("Sshkey", certname, ""))
}

func sshkey(title, key string) wire.Resource {
	r := rsrc("Sshkey", title, true, "ssh", "sshkey")
	r.Parameters = mustParams(map[string]any{"key": key})
	return r
}

func esc(ref string) string { return url.PathEscape(ref) }

// metagraphEnv: exporters a and b; c collects their Sshkeys, its copies
// elided; o collects with an override, so its copies are rows.
func metagraphEnv() *env {
	GinkgoHelper()
	e := newEnv()
	ka, kb := sshkey("a", "A"), sshkey("b", "B")
	e.catalog("a", []wire.Resource{ka}, nil)
	e.catalog("b", []wire.Resource{kb}, nil)
	e.collector("c", 0, nil, ka.Collected(), kb.Collected())
	oa, ob := ka.Collected(), kb.Collected()
	oa.Parameters = mustParams(map[string]any{"key": "A", "target": "/o"})
	ob.Parameters = mustParams(map[string]any{"key": "B", "target": "/o"})
	e.collector("o", 0, nil, oa, ob)
	Expect(e.st.ResourceCount()).To(BeEquivalentTo(2+2+4), "stored rows: want a's, b's, c's two own and o's four")
	return e
}

// A host's list, pages and tag search show the members its records stand
// for, merged in order with its rows.
var _ = Describe("materialised host resources", Ordered, func() {
	var e *env

	BeforeAll(func() { e = metagraphEnv() })

	DescribeTable("c's full list is the same at every page size",
		func(href string) {
			got, _ := pages(e, href, "resources", "ref")
			Expect(got).To(Equal([]string{"Class[main]", "File[/x]", "Sshkey[a]", "Sshkey[b]"}), href)
		},
		Entry("/v1/hosts/c/resources", "/v1/hosts/c/resources"),
		Entry("/v1/hosts/c/resources?limit=1", "/v1/hosts/c/resources?limit=1"),
		Entry("/v1/hosts/c/resources?limit=3", "/v1/hosts/c/resources?limit=3"),
	)

	DescribeTable("filtered lists",
		func(href string, want []string) {
			got, _ := pages(e, href, "resources", "ref")
			Expect(got).To(Equal(want), href)
		},
		Entry("/v1/hosts/c/resources?type=Sshkey&limit=1", "/v1/hosts/c/resources?type=Sshkey&limit=1", []string{"Sshkey[a]", "Sshkey[b]"}),
		Entry("/v1/hosts/c/resources?tag=ssh&limit=1", "/v1/hosts/c/resources?tag=ssh&limit=1", []string{"Sshkey[a]", "Sshkey[b]"}),
		Entry("/v1/hosts/c/resources?tag=file", "/v1/hosts/c/resources?tag=file", []string{"File[/x]"}),
		Entry("/v1/hosts/o/resources?limit=1", "/v1/hosts/o/resources?limit=1", []string{"Class[main]", "File[/x]", "Sshkey[a]", "Sshkey[b]"}),
	)
})

// A member reads as the collected copy, with the record's edges; the stored
// resources at the other end of those edges link back to every member;
// walks follow them.
var _ = Describe("materialised resource and edges", Ordered, func() {
	var e *env

	BeforeAll(func() { e = metagraphEnv() })

	It("reads a member as the collected copy", func() {
		m := e.mustGet("/v1/hosts/c/resources/" + esc("Sshkey[a]"))
		Expect(m["exported"]).To(BeFalse())
		Expect(m["file"]).To(BeNil())
		Expect(m["line"]).To(BeNil())
		Expect(m["parameters"]).To(Equal(map[string]any{"key": "A"}))
		Expect(m["tags"]).To(Equal([]any{"ssh", "sshkey"}))
	})

	DescribeTable("a member's links come from the record's edges",
		func(rel string, want []string) {
			m := e.mustGet("/v1/hosts/c/resources/" + esc("Sshkey[a]"))
			Expect(linkNames(m, rel)).To(Equal(want))
		},
		Entry("contained-in", "contained-in", []string{"Class[main]"}),
		Entry("before", "before", []string{"File[/x]"}),
		Entry("required-by", "required-by", []string{"File[/x]"}),
	)

	It("links File[/x] back to every member", func() {
		file := e.mustGet("/v1/hosts/c/resources/" + esc("File[/x]"))
		Expect(linkNames(file, "after")).To(Equal([]string{"Sshkey[a]", "Sshkey[b]"}))
	})

	It("links Class[main] to every member", func() {
		main := e.mustGet("/v1/hosts/c/resources/" + esc("Class[main]"))
		Expect(linkNames(main, "contains")).To(Equal([]string{"File[/x]", "Sshkey[a]", "Sshkey[b]"}))
	})

	It("walks dependencies from File[/x] to the members", func() {
		got, _ := walkNames(e, "/v1/hosts/c/resources/"+esc("File[/x]")+"/dependencies")
		Expect(got).To(Equal([]string{"Sshkey[a]", "Sshkey[b]"}))
	})

	It("walks dependents from a member to File[/x]", func() {
		got, _ := walkNames(e, "/v1/hosts/c/resources/"+esc("Sshkey[a]")+"/dependents")
		Expect(got).To(Equal([]string{"File[/x]"}))
	})

	It("does not find c's own never-exported Sshkey", func() {
		code, _ := e.get("/v1/hosts/c/resources/" + esc("Sshkey[c]"))
		Expect(code).To(Equal(http.StatusNotFound))
	})
})

// The user-approved semantics. A host's members are the current exports its
// records match, not its last compiled catalog: a changed export reads
// changed, a new exporter's appears, a deactivated exporter's goes. A record
// that does not stand for its members (o's override) shows its stored rows
// only.
var _ = Describe("materialised members follow current exports", Ordered, func() {
	var e *env

	BeforeAll(func() {
		e = metagraphEnv()
		e.catalogAt("a", t0.Add(time.Minute), []wire.Resource{sshkey("a", "A2")}, nil)
		e.catalog("d", []wire.Resource{sshkey("d", "D")}, nil)
		e.deactivate("b")
	})

	It("lists the current exporters' members for c", func() {
		got, _ := pages(e, "/v1/hosts/c/resources?type=Sshkey", "resources", "ref")
		Expect(got).To(Equal([]string{"Sshkey[a]", "Sshkey[d]"}))
	})

	It("reads the current export's parameters", func() {
		m := e.mustGet("/v1/hosts/c/resources/" + esc("Sshkey[a]"))
		Expect(m["parameters"]).To(Equal(map[string]any{"key": "A2"}))
	})

	It("drops a deactivated exporter's member", func() {
		code, _ := e.get("/v1/hosts/c/resources/" + esc("Sshkey[b]"))
		Expect(code).To(Equal(http.StatusNotFound))
	})

	It("shows o's stored rows only", func() {
		got, _ := pages(e, "/v1/hosts/o/resources?type=Sshkey", "resources", "ref")
		Expect(got).To(Equal([]string{"Sshkey[a]", "Sshkey[b]"}))
	})
})

// Type, type and title, and tag searches across hosts list members with
// rows, in each list's order, through pages of any size; deactivated
// collectors are left out.
var _ = Describe("materialised members across hosts", Ordered, func() {
	var e *env

	BeforeAll(func() {
		e = metagraphEnv()
		e.collector("c2", 0, nil, sshkey("a", "A").Collected(), sshkey("b", "B").Collected())
		e.collector("gone", 0, nil, sshkey("a", "A").Collected(), sshkey("b", "B").Collected())
		e.deactivate("gone")
	})

	It("still lists a deactivated collector's members under its own name", func() {
		got, _ := pages(e, "/v1/hosts/gone/resources?type=Sshkey", "resources", "ref")
		Expect(got).To(Equal([]string{"Sshkey[a]", "Sshkey[b]"}))
		Expect(e.mustGet("/v1/hosts/gone/resources/" + esc("Sshkey[a]"))["ref"]).To(Equal("Sshkey[a]"))
	})

	DescribeTable("type search lists each member's holder",
		func(limit int) {
			href := fmt.Sprintf("/v1/resources?type=Sshkey&limit=%d", limit)
			got, _ := pages(e, href, "resources", "certname")
			Expect(got).To(Equal([]string{"a", "c", "c2", "o", "b", "c", "c2", "o"}), href)
		},
		Entry("limit 1", 1), Entry("limit 2", 2), Entry("limit 3", 3), Entry("limit 100", 100),
	)

	DescribeTable("type and title search lists that title's holders",
		func(limit int) {
			href := fmt.Sprintf("/v1/resources?type=Sshkey&title=a&limit=%d", limit)
			got, _ := pages(e, href, "resources", "certname")
			Expect(got).To(Equal([]string{"a", "c", "c2", "o"}), href)
		},
		Entry("limit 1", 1), Entry("limit 2", 2), Entry("limit 3", 3), Entry("limit 100", 100),
	)

	DescribeTable("tag search lists every member once, in any order",
		func(limit int) {
			href := fmt.Sprintf("/v1/resources?tag=ssh&limit=%d", limit)
			got, _ := pages(e, href, "resources", "name")
			want := []string{}
			for _, h := range []string{"a", "c", "c2", "o"} {
				want = append(want, site+"/"+h+"/Sshkey[a]")
			}
			for _, h := range []string{"b", "c", "c2", "o"} {
				want = append(want, site+"/"+h+"/Sshkey[b]")
			}
			Expect(got).To(HaveLen(len(want)), href)
			Expect(sorted(got)).To(Equal(sorted(want)), href)
		},
		Entry("limit 1", 1), Entry("limit 2", 2), Entry("limit 3", 3), Entry("limit 100", 100),
	)
})

// A host whose record elides some copies and keeps another as a row (here an
// override of Sshkey[a], held in Class[other]) shows that row only: its
// record's member edges do not attach to it in links, walks or containment,
// and searches across hosts list it once.
var _ = Describe("shadowed members are not materialised", Ordered, func() {
	var e *env

	BeforeAll(func() {
		e = newEnv()
		ka, kb := sshkey("a", "A"), sshkey("b", "B")
		e.catalog("a", []wire.Resource{ka}, nil)
		e.catalog("b", []wire.Resource{kb}, nil)
		main, file, other := ref("Class", "main"), ref("File", "/x"), ref("Class", "other")
		oa := ka.Collected()
		oa.Parameters = mustParams(map[string]any{"key": "A", "target": "/o"})
		rs := []wire.Resource{rsrc("Class", "main", false, "class"), rsrc("Class", "other", false, "class"), rsrc("File", "/x", false, "file"), kb.Collected(), oa}
		es := []wire.Edge{{Source: main, Target: file, Relationship: "contains"}, {Source: main, Target: other, Relationship: "contains"},
			{Source: main, Target: kb.Ref(), Relationship: "contains"}, {Source: kb.Ref(), Target: file, Relationship: "before"},
			{Source: other, Target: ka.Ref(), Relationship: "contains"}}
		e.catalogAt("m", t0.Add(time.Minute), rs, es, query("Sshkey", "m", ""))
		Expect(e.st.ResourceCount()).To(BeEquivalentTo(2+4), "stored rows: want a's, b's and m's four (Sshkey[b] elided)")
	})

	DescribeTable("a resource's links",
		func(ref, rel string, want []string) {
			href := "/v1/hosts/m/resources/" + esc(ref)
			Expect(linkNames(e.mustGet(href), rel)).To(Equal(want), "%s %s", href, rel)
		},
		Entry("File[/x] after", "File[/x]", "after", []string{"Sshkey[b]"}),
		Entry("File[/x] requires", "File[/x]", "requires", []string{"Sshkey[b]"}),
		Entry("Class[main] contains", "Class[main]", "contains", []string{"Class[other]", "File[/x]", "Sshkey[b]"}),
		Entry("Class[other] contains", "Class[other]", "contains", []string{"Sshkey[a]"}),
		Entry("Sshkey[a] contained-in", "Sshkey[a]", "contained-in", []string{"Class[other]"}),
		Entry("Sshkey[a] before", "Sshkey[a]", "before", []string{}),
		Entry("Sshkey[b] contained-in", "Sshkey[b]", "contained-in", []string{"Class[main]"}),
		Entry("Sshkey[b] before", "Sshkey[b]", "before", []string{"File[/x]"}),
	)

	It("reads Sshkey[a] as the stored override", func() {
		m := e.mustGet("/v1/hosts/m/resources/" + esc("Sshkey[a]"))
		Expect(m["parameters"]).To(Equal(map[string]any{"key": "A", "target": "/o"}))
	})

	DescribeTable("walks",
		func(href string, want []string) {
			got, _ := walkNames(e, href)
			if len(want) == 0 {
				Expect(got).To(BeEmpty(), href)
				return
			}
			Expect(got).To(Equal(want), href)
		},
		Entry("File[/x] dependencies", "/v1/hosts/m/resources/"+esc("File[/x]")+"/dependencies", []string{"Sshkey[b]"}),
		Entry("Sshkey[a] dependents", "/v1/hosts/m/resources/"+esc("Sshkey[a]")+"/dependents", []string{}),
	)

	It("lists m's resources with each once", func() {
		got, _ := pages(e, "/v1/hosts/m/resources?limit=1", "resources", "ref")
		Expect(got).To(Equal([]string{"Class[main]", "Class[other]", "File[/x]", "Sshkey[a]", "Sshkey[b]"}))
	})

	DescribeTable("tag search across hosts lists m's rows once",
		func(limit int) {
			href := fmt.Sprintf("/v1/resources?tag=ssh&limit=%d", limit)
			got, _ := pages(e, href, "resources", "name")
			Expect(sorted(got)).To(Equal([]string{site + "/a/Sshkey[a]", site + "/b/Sshkey[b]", site + "/m/Sshkey[a]", site + "/m/Sshkey[b]"}), href)
		},
		Entry("limit 1", 1), Entry("limit 2", 2), Entry("limit 100", 100),
	)

	It("lists tag search results in the same order at every page size", func() {
		var lists [][]string
		for _, limit := range []int{1, 2, 100} {
			got, _ := pages(e, fmt.Sprintf("/v1/resources?tag=ssh&limit=%d", limit), "resources", "name")
			lists = append(lists, got)
		}
		Expect(lists[0]).To(Equal(lists[2]), "tag=ssh order differs by page size: %v", lists)
		Expect(lists[1]).To(Equal(lists[2]), "tag=ssh order differs by page size: %v", lists)
	})

	It("lists type search across hosts with m's rows once", func() {
		got, _ := pages(e, "/v1/resources?type=Sshkey&limit=1", "resources", "certname")
		Expect(got).To(Equal([]string{"a", "m", "b", "m"}))
	})
})

// A page across hosts reads which hosts store a ref as a row only for
// buckets it reaches where some collector's record materialises a member,
// once per bucket, so a type with many exports and few members costs no
// query per export, and a page without members none.
var _ = Describe("cross-host page holder reads", Ordered, func() {
	var (
		e     *env
		calls int
	)

	BeforeAll(func() {
		e = newEnv()
		var exports []wire.Resource
		for i := range 200 {
			k := sshkey(fmt.Sprintf("e%03d", i), "K")
			exports = append(exports, k)
			e.catalog(fmt.Sprintf("e%03d", i), []wire.Resource{k}, nil)
		}
		// c collects one title only, as an elided copy, so one bucket holds a
		// member.
		k := exports[150]
		main := ref("Class", "main")
		e.catalogAt("c", t0.Add(time.Minute), []wire.Resource{rsrc("Class", "main", false, "class"), k.Collected()},
			[]wire.Edge{{Source: main, Target: k.Ref(), Relationship: "contains"}},
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","c"]],["=","title","e150"]]`)
		inner := e.api.holders
		e.api.holders = func(ctx context.Context, typ string, titles []string) (map[string][]string, error) {
			calls++
			return inner(ctx, typ, titles)
		}
	})

	DescribeTable("reads holders only on the pages that reach the member",
		func(href string) {
			calls = 0
			got, n := pages(e, href, "resources", "name")
			Expect(got).To(HaveLen(201), href)
			Expect(slices.Contains(got, site+"/c/Sshkey[e150]")).To(BeTrue(), "%s: want c's member", href)
			// One bucket holds a member: its page looks it up, and so may the
			// page before, to know that it has a next one.
			Expect(n).To(Equal(5), href)
			Expect(calls).To(BeNumerically("<=", 2), "%s: %d holder lookups over %d pages", href, calls, n)
			Expect(calls).To(BeNumerically(">=", 1), href)
		},
		Entry("/v1/resources?type=Sshkey&limit=50", "/v1/resources?type=Sshkey&limit=50"),
		Entry("/v1/resources?tag=ssh&limit=50", "/v1/resources?tag=ssh&limit=50"),
	)
})

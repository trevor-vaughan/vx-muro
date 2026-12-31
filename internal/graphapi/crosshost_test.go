package graphapi

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// query is a collection query for typ by certname; filter is "" for none.
func query(typ, certname, filter string) string {
	q := `["and",["=","type","` + typ + `"],["=","exported",true],["not",["=","certname","` + certname + `"]]`
	if filter != "" {
		q += "," + filter
	}
	return q + "]"
}

// collecting stores a catalog for certname with own and, as Puppet would,
// the collected copy of every resource queries match now, except a title
// whose exporters' copies differ. override changes each copy, so that all of
// them are stored as rows.
func (e *env) collecting(certname string, own []wire.Resource, override bool, queries ...string) {
	GinkgoHelper()
	rs := slices.Clone(own)
	digests := map[wire.Ref]string{}
	var copies []wire.Resource
	for _, raw := range queries {
		q, err := collect.Parse([]byte(raw))
		Expect(err).NotTo(HaveOccurred())
		rows, _, err := e.idx.View(q.Type).Collect(context.Background(), q)
		Expect(err).NotTo(HaveOccurred())
		for _, row := range rows {
			r := row.Resource.Collected()
			if d, seen := digests[r.Ref()]; !seen {
				digests[r.Ref()] = row.CollectedDigest
				copies = append(copies, r)
			} else if d != row.CollectedDigest {
				digests[r.Ref()] = ""
			}
		}
	}
	for _, r := range copies {
		if digests[r.Ref()] == "" {
			continue
		}
		if override {
			r.Parameters = mustParams(map[string]any{"target": "/override"})
		}
		rs = append(rs, r)
	}
	e.catalogAt(certname, t0.Add(time.Minute), rs, nil, queries...)
}

const estateHosts = 12

// clash makes hosts that sort before and after every other export titles
// the estate already collects, with other parameters and tags.
func (e *env) clash() {
	GinkgoHelper()
	for _, h := range []string{"a-first", "z-last"} {
		var rs []wire.Resource
		for i, title := range []string{"h01", "h02", "h05", "h06", "h09", "h10", "late"} {
			r := rsrc("Sshkey", title, true, fmt.Sprintf("group%d", i%2), "ssh")
			r.Parameters = mustParams(map[string]any{"key": h, "peer": fmt.Sprintf("h%02d", i)})
			rs = append(rs, r, rsrc("Nagios_host", title+"-a", true, "nagios", h))
		}
		e.catalog(h, rs, nil)
	}
}

// estate is estateHosts hosts that export an Sshkey and two Nagios_hosts
// each and collect by type, title, parameter and tag, some with overrides,
// one deactivated; and a host that starts exporting after they compiled.
func estate() *env {
	GinkgoHelper()
	e := newEnv()
	name := func(i int) string { return fmt.Sprintf("h%02d", i%estateHosts) }
	own := func(i int) []wire.Resource {
		k := rsrc("Sshkey", name(i), true, fmt.Sprintf("group%d", i%3), "ssh")
		k.Parameters = mustParams(map[string]any{"key": name(i), "peer": name(i + 1)})
		return []wire.Resource{rsrc("Class", "main", false, "class"), k,
			rsrc("Nagios_host", name(i)+"-a", true, "nagios", "ssh"), rsrc("Nagios_host", name(i)+"-b", true, "nagios")}
	}
	for i := range estateHosts {
		e.catalog(name(i), own(i), nil)
	}
	for i := range estateHosts {
		h := name(i)
		switch i % 4 {
		case 0:
			e.collecting(h, own(i), false, query("Sshkey", h, ""))
		case 1:
			e.collecting(h, own(i), false, query("Sshkey", h, `["=","title","`+name(i+1)+`"]`), query("Sshkey", h, `["=","tag","group0"]`),
				query("Nagios_host", h, `["not",["=","title","h00-a"]]`))
		case 2:
			e.collecting(h, own(i), false, query("Sshkey", h, `["=",["parameter","peer"],"`+h+`"]`), query("Nagios_host", h, `["=","tag","ssh"]`))
		case 3:
			e.collecting(h, own(i), true, query("Sshkey", h, ""), query("Nagios_host", h, ""))
		}
	}
	stored, err := e.st.HostTitles(context.Background(), name(0), "Sshkey")
	Expect(err).NotTo(HaveOccurred())
	Expect(stored).To(Equal([]string{name(0)}), "h00's collected copies are rows, not members")
	e.deactivate(name(8))
	late := rsrc("Sshkey", "late", true, "group0", "ssh")
	e.catalog("late", []wire.Resource{late}, nil)
	return e
}

// found is a resource of a cross-host list with the sort key it should have.
type found struct {
	name string
	key  []string
}

// expected is what a list across hosts by type, title and tag ("" for any)
// must hold, from the active hosts' own lists and resources, in the order
// docs/api/openapi.yaml gives.
func (e *env) expected(typ, title, tag string) []found {
	GinkgoHelper()
	hosts, err := e.st.ActiveCertnames(context.Background(), "", 1000)
	Expect(err).NotTo(HaveOccurred())
	var out []found
	for _, h := range hosts {
		for _, it := range embedded(e.mustGet("/v1/hosts/"+h+"/resources?limit=1000"), "resources") {
			r := ref(it["type"].(string), it["title"].(string))
			if (typ != "" && r.Type != typ) || (title != "" && r.Title != title) {
				continue
			}
			res, _, err := e.api.lookupResource(context.Background(), h, r)
			Expect(err).NotTo(HaveOccurred())
			key := []string{r.Title, h}
			switch {
			case tag != "":
				if !slices.Contains(res.Tags, tag) {
					continue
				}
				key = []string{res.BodyDigest(), h, r.Type, r.Title}
			case title != "":
				key = []string{h}
			}
			out = append(out, found{it["name"].(string), key})
		}
	}
	slices.SortFunc(out, func(a, b found) int { return cmp.Or(slices.Compare(a.key, b.key), cmp.Compare(a.name, b.name)) })
	return out
}

// searchHref is a search across hosts without its limit.
func searchHref(typ, title, tag string) string {
	search := "/v1/resources?"
	for _, p := range [][2]string{{"type", typ}, {"title", title}, {"tag", tag}} {
		if p[1] != "" {
			search += p[0] + "=" + p[1] + "&"
		}
	}
	return search
}

// expectWalk follows next links from a search across hosts at several page
// sizes and checks every page against expected: its items, and a cursor
// that is its last item's sort key.
func (e *env) expectWalk(typ, title, tag string) {
	GinkgoHelper()
	want := e.expected(typ, title, tag)
	Expect(want).NotTo(BeEmpty())
	search := searchHref(typ, title, tag)
	for _, limit := range []int{1, 2, 3, 7, len(want), 1000} {
		e.expectPages(search, limit, want)
	}
}

// expectPages checks that search's list, read limit at a time, is want.
func (e *env) expectPages(search string, limit int, want []found) {
	GinkgoHelper()
	href := fmt.Sprintf("%slimit=%d", search, limit)
	for page := range slices.Chunk(want, limit) {
		Expect(href).NotTo(BeEmpty(), "%s limit %d: no next link, want %v", search, limit, page)
		m := e.mustGet(href)
		var names []string
		for _, f := range page {
			names = append(names, f.name)
		}
		Expect(field(embedded(m, "resources"), "name")).To(Equal(names), href)
		href = ""
		if _, more := m["_links"].(map[string]any)["next"]; more {
			href = link(m, "next")
			Expect(cursorOf(href)).To(Equal(page[len(page)-1].key), href)
		}
	}
	Expect(href).To(BeEmpty(), "%s limit %d: a next link after the last resource", search, limit)
}

// cursorOf decodes the after parameter of href.
func cursorOf(href string) []string {
	GinkgoHelper()
	req, err := url.Parse(href)
	Expect(err).NotTo(HaveOccurred())
	raw, err := base64.RawURLEncoding.DecodeString(req.Query().Get("after"))
	Expect(err).NotTo(HaveOccurred())
	var keys []string
	Expect(json.Unmarshal(raw, &keys)).To(Succeed())
	return keys
}

// A search across hosts is the active hosts' own lists put together: the
// same resources, each once, in one order whatever the page size.
var _ = Describe("a search across hosts agrees with the hosts' own lists", func() {
	DescribeTable("over every page",
		func(typ, title, tag string) { estate().expectWalk(typ, title, tag) },
		Entry("type Sshkey", "Sshkey", "", ""),
		Entry("type Nagios_host", "Nagios_host", "", ""),
		Entry("type and title", "Sshkey", "h06", ""),
		Entry("type and a title exported late", "Sshkey", "late", ""),
		Entry("tag over two types", "", "", "ssh"),
		Entry("tag of one group", "", "", "group0"),
		Entry("type and tag", "Nagios_host", "", "ssh"),
		Entry("type, title and tag", "Sshkey", "h06", "group0"),
	)

	DescribeTable("when several hosts export one title",
		func(typ, title, tag string) {
			e := estate()
			e.clash()
			e.expectWalk(typ, title, tag)
		},
		Entry("type Sshkey", "Sshkey", "", ""),
		Entry("type Nagios_host", "Nagios_host", "", ""),
		Entry("type and title", "Sshkey", "h06", ""),
		Entry("tag over two types", "", "", "ssh"),
		Entry("tag of one group", "", "", "group0"),
		Entry("tag of the last exporter", "", "", "z-last"),
		Entry("type, title and tag", "Sshkey", "h06", "group1"),
	)
})

// Hosts leave while a client walks. The pages after its cursor are then the
// rest of what the remaining hosts list, whether or not the resource the
// cursor names still exists.
var _ = Describe("a search across hosts whose hosts leave between two pages", func() {
	DescribeTable("continues after the cursor",
		func(typ, title, tag, last string) {
			e := estate()
			e.clash()
			// Only solo exports this title, and only as members do others hold it.
			e.catalog("solo", []wire.Resource{rsrc("Sshkey", "h03-solo", true, "ssh")}, nil)
			before := e.expected(typ, title, tag)
			seen := 1 + slices.IndexFunc(before, func(f found) bool { return f.name == site+"/"+last })
			Expect(seen).To(BeNumerically(">", 0), "%s is not listed", last)
			search := searchHref(typ, title, tag)
			next := link(e.mustGet(fmt.Sprintf("%slimit=%d", search, seen)), "next")
			cursor := cursorOf(next)
			Expect(cursor).To(Equal(before[seen-1].key))

			e.deactivate("a-first") // the first exporter of every title it has
			e.deactivate("solo")
			after := e.expected(typ, title, tag)
			gone := !slices.ContainsFunc(after, func(f found) bool { return f.name == site+"/"+last })
			Expect(gone).To(BeTrue(), "%s is still listed", last)
			rest := slices.DeleteFunc(after, func(f found) bool { return slices.Compare(f.key, cursor) <= 0 })
			Expect(rest).NotTo(BeEmpty())
			for _, limit := range []int{1, 3, 1000} {
				e.expectPages(search+"after="+encodeCursor(cursor)+"&", limit, rest)
			}
		},
		Entry("type, the cursor's host gone", "Sshkey", "", "", "a-first/Sshkey[h05]"),
		Entry("type, the cursor's title gone", "Sshkey", "", "", "h00/Sshkey[h03-solo]"),
		Entry("type and title, the cursor's host gone", "Sshkey", "h06", "", "a-first/Sshkey[h06]"),
		Entry("tag, the cursor's host gone", "", "", "ssh", "a-first/Sshkey[h05]"),
		Entry("tag, the cursor's title gone", "", "", "ssh", "h00/Sshkey[h03-solo]"),
	)
})

// A collector has one copy of a title however many hosts export it: that of
// the first record that matches it, and of that record's matches the first
// by certname. A search must not list the collector for the other copies.
var _ = Describe("several exporters of one title", Ordered, func() {
	var e *env
	export := func(title, key string, tags ...string) wire.Resource {
		r := rsrc("Sshkey", title, true, tags...)
		r.Parameters = mustParams(map[string]any{"key": key})
		return r
	}

	BeforeAll(func() {
		e = newEnv()
		e.catalog("e1", []wire.Resource{export("own", "E1", "one", "ssh")}, nil)
		e.catalog("e2", []wire.Resource{export("own2", "E2", "ssh", "two")}, nil)
		e.collecting("c", nil, false, query("Sshkey", "c", ""))
		// p's record for tag one is before its record for tag two.
		e.collecting("p", nil, false, query("Sshkey", "p", `["=","tag","two"]`), query("Sshkey", "p", `["=","tag","one"]`))
		// q's first record matched nothing at its compile, so it stands for no
		// copy, and a title it matches since is no member of q's.
		e.collecting("q", nil, false, query("Sshkey", "q", `["=","tag","new"]`),
			query("Sshkey", "q", `["or",["=","title","own"],["=","title","unheld"]]`))
		e.catalogAt("e1", t0.Add(time.Minute), []wire.Resource{export("own", "E1", "one", "ssh"), export("unheld", "E1", "ssh"),
			export("shared", "E1", "one", "ssh"), export("ranked", "E1", "ssh", "two")}, nil)
		e.catalogAt("e2", t0.Add(time.Minute), []wire.Resource{export("own2", "E2", "ssh", "two"), export("unheld", "E2", "new", "ssh"),
			export("shared", "E2", "ssh", "two"), export("ranked", "E2", "one", "ssh")}, nil)
	})

	DescribeTable("a member is the copy of the first record, then the first certname",
		func(host, title, key string) {
			m := e.mustGet("/v1/hosts/" + host + "/resources/" + esc("Sshkey["+title+"]"))
			Expect(m["parameters"]).To(Equal(map[string]any{"key": key}))
		},
		Entry("one record: the first certname", "c", "shared", "E1"),
		Entry("one record: the first certname, whatever the tags", "c", "ranked", "E1"),
		Entry("two records: the first certname matches the first record", "p", "shared", "E1"),
		Entry("two records: only the second certname matches the first record", "p", "ranked", "E2"),
	)

	It("has no member where the first matching record stands for none", func() {
		Expect(e.mustGet("/v1/hosts/q/resources/" + esc("Sshkey[own]"))["exported"]).To(BeFalse())
		code, _ := e.get("/v1/hosts/q/resources/" + esc("Sshkey[unheld]"))
		Expect(code).To(Equal(http.StatusNotFound))
	})

	DescribeTable("a search lists the collector for its own copy only",
		func(search string, want []string) {
			for _, limit := range []int{1, 2, 100} {
				got, _ := pages(e, fmt.Sprintf("/v1/resources?type=Sshkey&%s&limit=%d", search, limit), "resources", "certname")
				Expect(sorted(got)).To(Equal(want), "%s limit %d", search, limit)
			}
		},
		Entry("shared", "title=shared", []string{"c", "e1", "e2", "p"}),
		Entry("shared, any copy's tag", "title=shared&tag=ssh", []string{"c", "e1", "e2", "p"}),
		Entry("shared, the first exporter's tag", "title=shared&tag=one", []string{"c", "e1", "p"}),
		Entry("shared, the second exporter's tag", "title=shared&tag=two", []string{"e2"}),
		Entry("unheld, claimed by a record that stands for no copy", "title=unheld", []string{"c", "e1", "e2"}),
		Entry("ranked, any copy's tag", "title=ranked&tag=ssh", []string{"c", "e1", "e2", "p"}),
		Entry("ranked, the first exporter's tag", "title=ranked&tag=two", []string{"c", "e1"}),
		Entry("ranked, the second exporter's tag", "title=ranked&tag=one", []string{"e2", "p"}),
	)
})

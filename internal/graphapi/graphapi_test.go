package graphapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

const site = "site.example"

type env struct {
	api *api
	st  *store.Store
	idx *collect.Index
	srv *httptest.Server
}

// newEnv builds a store, index and server; cleanup runs when the enclosing
// spec (or Ordered container, from BeforeAll) ends.
func newEnv() *env {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(GinkgoT().TempDir(), 4, log)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		Expect(st.Close()).To(Succeed())
	})
	e := &env{st: st, idx: collect.NewIndex()}
	cfg := config.Config{Site: site, MaxPageSize: 1000, MaxWalkDepth: 10}
	e.api = New(st, e.idx, cfg, log).(*api)
	e.srv = httptest.NewServer(e.api)
	DeferCleanup(e.srv.Close)
	return e
}

var t0 = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

func ref(typ, title string) wire.Ref { return wire.Ref{Type: typ, Title: title} }

func rsrc(typ, title string, exported bool, tags ...string) wire.Resource {
	return wire.Resource{Type: typ, Title: title, Exported: exported, Tags: tags,
		File: "site.pp", Line: 3, Parameters: mustParams(map[string]any{"ensure": "present"})}
}

// catalog stores a catalog for certname, keeping the export index in step,
// with one collection record per full collection query in queries.
func (e *env) catalog(certname string, rs []wire.Resource, es []wire.Edge, queries ...string) {
	GinkgoHelper()
	e.catalogAt(certname, t0, rs, es, queries...)
}

// catalogAt is catalog produced at ts. Its collection records are staged
// and taken as the server does, so they carry what each query matched.
func (e *env) catalogAt(certname string, ts time.Time, rs []wire.Resource, es []wire.Edge, queries ...string) {
	GinkgoHelper()
	staging := collect.NewStaging(time.Hour, time.Now)
	for _, raw := range queries {
		q, err := collect.Parse([]byte(raw))
		Expect(err).NotTo(HaveOccurred())
		view := e.idx.View(q.Type)
		rows, digest, err := view.Collect(context.Background(), q)
		Expect(err).NotTo(HaveOccurred())
		staging.Record(q, digest, view, rows)
	}
	recs := staging.Staged(certname).Take()
	c := wire.Catalog{Certname: certname, Environment: "production", Producer: "puppet", Version: "1",
		ProducerTimestamp: ts, Resources: rs, Edges: es}
	_, err := e.st.ReplaceCatalog(context.Background(), time.Now().Add(testenv.Patience), c, recs,
		func(r store.CatalogResult) {
			e.idx.Apply(r.Exports)
		})
	Expect(err).NotTo(HaveOccurred())
}

func (e *env) facts(certname, values string) {
	GinkgoHelper()
	body := fmt.Sprintf(`{"certname":%q,"environment":"production","producer_timestamp":"2026-12-16T10:00:00.000Z","producer":"puppet","values":%s}`, certname, values)
	f, err := wire.DecodeFacts(strings.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	_, err = e.st.ReplaceFacts(context.Background(), time.Now().Add(testenv.Patience), f, nil)
	Expect(err).NotTo(HaveOccurred())
}

func (e *env) deactivate(certname string) {
	GinkgoHelper()
	d := wire.Deactivate{Certname: certname, ProducerTimestamp: t0.Add(time.Hour)}
	_, err := e.st.Deactivate(context.Background(), time.Now().Add(testenv.Patience), d, e.idx.RemoveHost)
	Expect(err).NotTo(HaveOccurred())
}

// get fetches href (a path and query, escaped) and decodes a JSON body.
func (e *env) get(href string) (int, map[string]any) {
	GinkgoHelper()
	return e.do(http.MethodGet, href)
}

func (e *env) do(method, href string) (int, map[string]any) {
	GinkgoHelper()
	req, err := http.NewRequest(method, e.srv.URL+href, nil)
	Expect(err).NotTo(HaveOccurred())
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() {
		Expect(resp.Body.Close()).To(Succeed())
	}()
	raw, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	ct := resp.Header.Get("Content-Type")
	if resp.StatusCode == http.StatusOK {
		Expect(ct).To(Equal("application/hal+json"), "GET %s: Content-Type", href)
	} else {
		Expect(ct).To(Equal("application/json"), "%s %s: error body %q is not one-line JSON", method, href, raw)
		Expect(strings.TrimSpace(string(raw))).NotTo(ContainSubstring("\n"), "%s %s: error body %q is not one-line JSON", method, href, raw)
		Expect(string(raw)).To(HavePrefix(`{"error":`), "%s %s: error body %q is not one-line JSON", method, href, raw)
	}
	var m map[string]any
	Expect(json.Unmarshal(raw, &m)).To(Succeed(), "%s %s: %d %s", method, href, resp.StatusCode, raw)
	return resp.StatusCode, m
}

func (e *env) mustGet(href string) map[string]any {
	GinkgoHelper()
	code, m := e.get(href)
	Expect(code).To(Equal(http.StatusOK), "GET %s: %v", href, m)
	return m
}

func link(m map[string]any, rel string) string {
	GinkgoHelper()
	l, ok := m["_links"].(map[string]any)[rel].(map[string]any)
	Expect(ok).To(BeTrue(), "no %s link in %v", rel, m["_links"])
	return l["href"].(string)
}

// linkNames returns the name of every link in the array relation rel.
func linkNames(m map[string]any, rel string) []string {
	GinkgoHelper()
	ls, ok := m["_links"].(map[string]any)[rel].([]any)
	Expect(ok).To(BeTrue(), "no %s link array in %v", rel, m["_links"])
	names := []string{}
	for _, l := range ls {
		names = append(names, l.(map[string]any)["name"].(string))
	}
	return names
}

func embedded(m map[string]any, key string) []map[string]any {
	GinkgoHelper()
	raw, ok := m["_embedded"].(map[string]any)[key].([]any)
	Expect(ok).To(BeTrue(), "no _embedded.%s in %v", key, m)
	out := []map[string]any{}
	for _, x := range raw {
		out = append(out, x.(map[string]any))
	}
	return out
}

func field(items []map[string]any, key string) []string {
	out := []string{}
	for _, it := range items {
		out = append(out, it[key].(string))
	}
	return out
}

// chain builds A -> B -> C -> D -> E with mixed ordering relationships and a
// containment edge that walks must not follow.
func chain(e *env) {
	GinkgoHelper()
	n := func(s string) wire.Ref { return ref("Exec", s) }
	var rs []wire.Resource
	for _, s := range []string{"A", "B", "C", "D", "E", "X"} {
		rs = append(rs, rsrc("Exec", s, false))
	}
	e.catalog("h", rs, []wire.Edge{
		{Source: n("A"), Target: n("B"), Relationship: "before"},
		{Source: n("B"), Target: n("C"), Relationship: "required-by"},
		{Source: n("C"), Target: n("D"), Relationship: "notifies"},
		{Source: n("D"), Target: n("E"), Relationship: "subscription-of"},
		{Source: n("A"), Target: n("C"), Relationship: "before"},
		{Source: n("A"), Target: n("X"), Relationship: "contains"},
	})
}

func walkNames(e *env, href string) ([]string, []float64) {
	GinkgoHelper()
	items := embedded(e.mustGet(href), "resources")
	var depths []float64
	for _, it := range items {
		depths = append(depths, it["depth"].(float64))
		code, _ := e.get(link(it, "self"))
		Expect(code).To(Equal(http.StatusOK), "walk item %v self link", it["name"])
	}
	return field(items, "ref"), depths
}

// pages follows next links from href, returning every embedded item's field
// and the number of pages.
func pages(e *env, href, key, fieldName string) ([]string, int) {
	GinkgoHelper()
	var all []string
	n := 0
	for href != "" {
		m := e.mustGet(href)
		n++
		all = append(all, field(embedded(m, key), fieldName)...)
		href = ""
		if l, ok := m["_links"].(map[string]any)["next"].(map[string]any); ok {
			href = l["href"].(string)
		}
		Expect(n).To(BeNumerically("<=", 10), "too many pages")
	}
	return all, n
}

// sorted returns a sorted copy of s.
func sorted(s []string) []string { return slices.Sorted(slices.Values(s)) }

var _ = Describe("resource refs", Ordered, func() {
	titles := []string{"/etc/motd", "echo [x]", "a b", "ünï", "%2F", "a//b", "]["}
	var (
		e     *env
		items []map[string]any
	)

	BeforeAll(func() {
		e = newEnv()
		var rs []wire.Resource
		for _, title := range titles {
			rs = append(rs, rsrc("File", title, false))
		}
		e.catalog("web 1.example", rs, nil)
		list := e.mustGet(link(e.mustGet("/v1/hosts/"+url.PathEscape("web 1.example")), "resources"))
		items = embedded(list, "resources")
	})

	It("lists every resource", func() {
		Expect(items).To(HaveLen(len(titles)))
	})

	DescribeTable("round-trips a listed resource through its self link",
		func(title string) {
			var it map[string]any
			for _, c := range items {
				if c["title"] == title {
					it = c
				}
			}
			Expect(it).NotTo(BeNil(), "no listed resource titled %q", title)
			self := link(it, "self")
			got := e.mustGet(self)
			Expect(got["type"]).To(Equal(it["type"]), "self %s type", self)
			Expect(got["title"]).To(Equal(it["title"]), "self %s title", self)
			Expect(link(got, "self")).To(Equal(self), "self link changed")
			Expect(got["name"]).To(Equal(site + "/web 1.example/File[" + title + "]"))
			Expect(got["site"]).To(Equal(site))
		},
		Entry("/etc/motd", "/etc/motd"),
		Entry("echo [x]", "echo [x]"),
		Entry("a b", "a b"),
		Entry("ünï", "ünï"),
		Entry("%2F", "%2F"),
		Entry("a//b", "a//b"),
		Entry("][", "]["),
	)

	DescribeTable("finds a resource by its escaped ref",
		func(title string) {
			href := "/v1/hosts/" + url.PathEscape("web 1.example") + "/resources/" + url.PathEscape("File["+title+"]")
			Expect(e.mustGet(href)["title"]).To(Equal(title), "GET %s", href)
		},
		Entry("/etc/motd", "/etc/motd"),
		Entry("echo [x]", "echo [x]"),
		Entry("a b", "a b"),
		Entry("ünï", "ünï"),
		Entry("%2F", "%2F"),
		Entry("a//b", "a//b"),
		Entry("][", "]["),
	)
})

var _ = Describe("host links", Ordered, func() {
	var e *env
	var host map[string]any
	// written holds, per host body key, the clock before and after the write
	// whose time the key reports.
	written := map[string][2]time.Time{}

	BeforeAll(func() {
		e = newEnv()
		main, file, svc := ref("Class", "Main"), ref("File", "/etc/app.conf"), ref("Service", "app")
		from := time.Now()
		e.facts("a", `{"os":{"family":"RedHat"}}`)
		to := time.Now()
		written["facts_timestamp"] = [2]time.Time{from, to}
		// Store the catalog in a later millisecond, so that neither timestamp
		// can pass for the other.
		Eventually(func() int64 { return time.Now().UnixMilli() }).Should(BeNumerically(">", to.UnixMilli()))
		from = time.Now()
		e.catalog("a", []wire.Resource{rsrc("Class", "Main", false), rsrc("File", "/etc/app.conf", false), rsrc("Service", "app", false), rsrc("Sshkey", "a", true)},
			[]wire.Edge{{Source: main, Target: file, Relationship: "contains"}, {Source: file, Target: svc, Relationship: "notifies"}},
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","a"]]]`)
		written["catalog_timestamp"] = [2]time.Time{from, time.Now()}
		e.catalog("b", []wire.Resource{rsrc("Sshkey", "b", true)}, nil,
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","b"]]]`)
		host = e.mustGet("/v1/hosts/a")
	})

	DescribeTable("host body field",
		func(key string, want any) {
			Expect(host[key]).To(Equal(want))
		},
		Entry("certname", "certname", "a"),
		Entry("site", "site", site),
		Entry("name", "name", site+"/a"),
		Entry("state", "state", "active"),
		Entry("facts_environment", "facts_environment", "production"),
		Entry("catalog_environment", "catalog_environment", "production"),
	)

	// The times are when vx-muro stored each document, to the millisecond.
	DescribeTable("host timestamp",
		func(key string) {
			s, _ := host[key].(string)
			at, err := time.Parse("2006-01-02T15:04:05.000Z07:00", s)
			Expect(err).NotTo(HaveOccurred(), "host %s = %v", key, host[key])
			Expect(at).To(BeTemporally(">=", written[key][0].Truncate(time.Millisecond)))
			Expect(at).To(BeTemporally("<=", written[key][1]))
		},
		Entry("facts_timestamp", "facts_timestamp"),
		Entry("catalog_timestamp", "catalog_timestamp"),
	)

	// The store's own clock sets last_seen, as it does the two above.
	It("says when the host was last seen", func() {
		Expect(host["last_seen"]).To(BeAssignableToTypeOf(""))
		Expect(host["last_seen"]).NotTo(BeEmpty())
	})

	DescribeTable("host link resolves to a body with a self link",
		func(rel string) {
			href := link(host, rel)
			got := e.mustGet(href)
			Expect(link(got, "self")).NotTo(BeEmpty(), "%s (%s) has no self link", rel, href)
		},
		Entry("self", "self"),
		Entry("facts", "facts"),
		Entry("resources", "resources"),
		Entry("collected-from", "collected-from"),
		Entry("collected-by", "collected-by"),
	)

	It("serves the facts document", func() {
		facts := e.mustGet(link(host, "facts"))
		v, _ := json.Marshal(facts["values"])
		Expect(string(v)).To(Equal(`{"os":{"family":"RedHat"}}`))
		Expect(link(facts, "host")).To(Equal("/v1/hosts/a"))
	})

	// Walk every link of every resource, arrays included.
	It("serves every link of every resource", func() {
		for _, it := range embedded(e.mustGet(link(host, "resources")), "resources") {
			res := e.mustGet(link(it, "self"))
			for rel, l := range res["_links"].(map[string]any) {
				var hrefs []string
				switch l := l.(type) {
				case map[string]any:
					hrefs = append(hrefs, l["href"].(string))
				case []any:
					for _, x := range l {
						hrefs = append(hrefs, x.(map[string]any)["href"].(string))
					}
				}
				for _, href := range hrefs {
					code, body := e.get(href)
					Expect(code).To(Equal(http.StatusOK), "%s link %s of %v: %v", rel, href, it["name"], body)
				}
			}
		}
	})
})

// The host body's environment: the catalog environment, else the facts
// environment, else null, beside the two detailed fields.
var _ = Describe("host environment", Ordered, func() {
	var e *env

	BeforeAll(func() {
		e = newEnv()
		ctx, deadline := context.Background(), time.Now().Add(testenv.Patience)
		storeFacts := func(certname, environment string) {
			body := fmt.Sprintf(`{"certname":%q,"environment":%q,"producer_timestamp":"2026-12-16T10:00:00.000Z","producer":"puppet","values":{}}`, certname, environment)
			f, err := wire.DecodeFacts(strings.NewReader(body))
			Expect(err).NotTo(HaveOccurred())
			_, err = e.st.ReplaceFacts(ctx, deadline, f, nil)
			Expect(err).NotTo(HaveOccurred())
		}
		storeCatalog := func(certname, environment string) {
			c := wire.Catalog{Certname: certname, Environment: environment, Producer: "puppet", Version: "1", ProducerTimestamp: t0}
			_, err := e.st.ReplaceCatalog(ctx, deadline, c, nil, func(store.CatalogResult) {})
			Expect(err).NotTo(HaveOccurred())
		}
		storeFacts("both", "dev")
		storeCatalog("both", "production")
		storeFacts("facts-only", "dev")
		storeCatalog("catalog-only", "production")
		e.deactivate("neither")
	})

	DescribeTable("environment, facts_environment, catalog_environment",
		func(certname string, environment, facts, catalog any) {
			host := e.mustGet("/v1/hosts/" + certname)
			Expect([]any{host["environment"], host["facts_environment"], host["catalog_environment"]}).
				To(Equal([]any{environment, facts, catalog}))
			Expect(host).To(HaveKey("environment"), "host body has no environment key")
		},
		Entry("both", "both", "production", "dev", "production"),
		Entry("facts-only", "facts-only", "dev", "dev", nil),
		Entry("catalog-only", "catalog-only", "production", nil, "production"),
		Entry("neither", "neither", nil, nil, nil),
	)
})

var _ = Describe("edge links", Ordered, func() {
	var got map[string]any

	BeforeAll(func() {
		e := newEnv()
		r := ref("File", "/r")
		es := []wire.Edge{
			{Source: ref("Class", "Main"), Target: r, Relationship: "contains"},
			{Source: r, Target: ref("File", "/child"), Relationship: "contains"},
			{Source: ref("Package", "p"), Target: r, Relationship: "before"},
			{Source: ref("User", "u"), Target: r, Relationship: "required-by"},
			{Source: r, Target: ref("Exec", "e"), Relationship: "required-by"},
			{Source: r, Target: ref("Service", "s"), Relationship: "notifies"},
			{Source: r, Target: ref("Service", "t"), Relationship: "subscription-of"},
			{Source: ref("Exec", "refresh"), Target: r, Relationship: "notifies"},
		}
		var rs []wire.Resource
		for _, x := range []wire.Ref{r, ref("Class", "Main"), ref("File", "/child"), ref("Package", "p"), ref("User", "u"),
			ref("Exec", "e"), ref("Service", "s"), ref("Service", "t"), ref("Exec", "refresh")} {
			rs = append(rs, rsrc(x.Type, x.Title, false))
		}
		e.catalog("h", rs, es)
		got = e.mustGet("/v1/hosts/h/resources/" + url.PathEscape("File[/r]"))
	})

	DescribeTable("relation links",
		func(rel string, want []string) {
			Expect(linkNames(got, rel)).To(Equal(want))
		},
		Entry("contained-in", "contained-in", []string{"Class[Main]"}),
		Entry("contains", "contains", []string{"File[/child]"}),
		Entry("requires", "requires", []string{"Package[p]", "User[u]"}),
		Entry("required-by", "required-by", []string{"Exec[e]"}),
		Entry("notifies", "notifies", []string{"Service[s]", "Service[t]"}),
		Entry("notified-by", "notified-by", []string{"Exec[refresh]"}),
		Entry("before", "before", []string{"Exec[e]", "Service[s]", "Service[t]"}),
		Entry("after", "after", []string{"Exec[refresh]", "Package[p]", "User[u]"}),
	)

	It("links back to the host", func() {
		Expect(link(got, "host")).To(Equal("/v1/hosts/h"))
	})

	DescribeTable("resource body field",
		func(key string, want any) {
			Expect(got[key]).To(Equal(want))
		},
		Entry("type", "type", "File"),
		Entry("title", "title", "/r"),
		Entry("file", "file", "site.pp"),
		Entry("line", "line", 3.0),
		Entry("exported", "exported", false),
	)

	It("serves the parameters", func() {
		p, _ := json.Marshal(got["parameters"])
		Expect(string(p)).To(Equal(`{"ensure":"present"}`))
	})

	// The bytes, not the decoded tree: HTML characters stay unescaped, U+2028
	// is escaped, numbers keep their spelling and names come sorted.
	DescribeTable("writes the parameters as the canonical object",
		func(title, want string) {
			e := newEnv()
			tricky := wire.Resource{Type: "File", Title: "/tricky", Tags: []string{"file"}, Parameters: mustParams(map[string]any{
				"n":    map[string]any{"b": map[string]any{}, "a": []any{json.Number("1e3"), json.Number("-0"), json.Number("1.0"), nil, true}},
				"<k>&": "v<>&\u2028é",
			})}
			bare := wire.Resource{Type: "File", Title: "/bare", Tags: []string{"file"}}
			e.catalog("h", []wire.Resource{tricky, bare}, nil)
			resp, err := http.Get(e.srv.URL + "/v1/hosts/h/resources/" + url.PathEscape("File["+title+"]"))
			Expect(err).NotTo(HaveOccurred())
			raw, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Body.Close()).To(Succeed())
			Expect(string(raw)).To(ContainSubstring(want))
		},
		Entry("HTML, U+2028, nested objects, number spellings", "/tricky", `"parameters":{"<k>&":"v<>&\u2028é","n":{"a":[1e3,-0,1.0,null,true],"b":{}}},`),
		Entry("no parameters", "/bare", `"parameters":{},`),
	)
})

var _ = Describe("walks", func() {
	Describe("depth bound", Ordered, func() {
		var e *env
		base := "/v1/hosts/h/resources/"

		BeforeAll(func() {
			e = newEnv()
			chain(e)
		})

		DescribeTable("dependents and dependencies",
			func(href string, wantNames []string, wantDepths []float64) {
				names, depths := walkNames(e, href)
				Expect(names).To(Equal(wantNames), "GET %s names", href)
				Expect(depths).To(Equal(wantDepths), "GET %s depths", href)
			},
			Entry("A dependents depth=1", base+"Exec%5BA%5D/dependents?depth=1", []string{"Exec[B]", "Exec[C]"}, []float64{1, 1}),
			Entry("A dependents depth=2", base+"Exec%5BA%5D/dependents?depth=2", []string{"Exec[B]", "Exec[C]", "Exec[D]"}, []float64{1, 1, 2}),
			Entry("A dependents unbounded", base+"Exec%5BA%5D/dependents", []string{"Exec[B]", "Exec[C]", "Exec[D]", "Exec[E]"}, []float64{1, 1, 2, 3}),
			Entry("E dependencies depth=1", base+"Exec%5BE%5D/dependencies?depth=1", []string{"Exec[D]"}, []float64{1}),
			Entry("E dependencies depth=3", base+"Exec%5BE%5D/dependencies?depth=3", []string{"Exec[D]", "Exec[C]", "Exec[A]", "Exec[B]"}, []float64{1, 2, 3, 3}),
			Entry("X dependencies unbounded", base+"Exec%5BX%5D/dependencies", []string{}, []float64(nil)),
		)
	})

	Describe("cycle", Ordered, func() {
		var e *env
		base := "/v1/hosts/h/resources/Exec%5BA%5D/"

		BeforeAll(func() {
			e = newEnv()
			a, b, c := ref("Exec", "A"), ref("Exec", "B"), ref("Exec", "C")
			e.catalog("h", []wire.Resource{rsrc("Exec", "A", false), rsrc("Exec", "B", false), rsrc("Exec", "C", false)}, []wire.Edge{
				{Source: a, Target: b, Relationship: "before"},
				{Source: b, Target: a, Relationship: "notifies"},
				{Source: b, Target: c, Relationship: "before"},
			})
		})

		DescribeTable("terminates",
			func(href string, want []string) {
				names, _ := walkNames(e, href)
				Expect(names).To(Equal(want), "GET %s", href)
			},
			Entry("dependents", base+"dependents", []string{"Exec[B]", "Exec[C]"}),
			Entry("dependencies", base+"dependencies", []string{"Exec[B]"}),
		)
	})

	Describe("depth above max", Ordered, func() {
		var e *env

		BeforeAll(func() {
			e = newEnv()
			chain(e)
		})

		DescribeTable("is refused with 400",
			func(q string) {
				href := "/v1/hosts/h/resources/Exec%5BA%5D/dependents?" + q
				code, body := e.get(href)
				Expect(code).To(Equal(http.StatusBadRequest), "GET %s: %v", href, body)
			},
			Entry("depth=11", "depth=11"),
			Entry("depth=0", "depth=0"),
			Entry("depth=-1", "depth=-1"),
			Entry("depth=x", "depth=x"),
			Entry("depth=1&depth=2", "depth=1&depth=2"),
			Entry("deep=1", "deep=1"),
		)

		It("names max_walk_depth in the error", func() {
			_, body := e.get("/v1/hosts/h/resources/Exec%5BA%5D/dependents?depth=11")
			Expect(body["error"]).To(ContainSubstring("max_walk_depth"))
		})

		It("accepts depth at the max", func() {
			code, _ := e.get("/v1/hosts/h/resources/Exec%5BA%5D/dependents?depth=10")
			Expect(code).To(Equal(http.StatusOK))
		})
	})
})

var _ = Describe("hosts by fact", Ordered, func() {
	var e *env

	BeforeAll(func() {
		e = newEnv()
		e.facts("a", `{"os":{"family":"RedHat"},"cores":4,"virtual":true,"disks":["sda","sdb"]}`)
		e.facts("b", `{"os":{"family":"RedHat"},"cores":"4","virtual":"true"}`)
		e.facts("c", `{"os":{"family":"Debian"},"cores":8}`)
		e.facts("gone", `{"os":{"family":"RedHat"}}`)
		e.deactivate("gone")
	})

	DescribeTable("lists the matching hosts",
		func(query string, want []string) {
			got := embedded(e.mustGet("/v1/hosts?"+query), "hosts")
			Expect(field(got, "certname")).To(Equal(want), "?%s", query)
			for _, h := range got {
				code, _ := e.get(link(h, "self"))
				Expect(code).To(Equal(http.StatusOK), "host self link %s", link(h, "self"))
			}
		},
		Entry("fact=os.family&value=RedHat", "fact=os.family&value=RedHat", []string{"a", "b"}),
		Entry("fact=os.family&value=%22RedHat%22", "fact=os.family&value=%22RedHat%22", []string{"a", "b"}),
		Entry("fact=cores&value=4", "fact=cores&value=4", []string{"a"}),
		Entry("fact=cores&value=%224%22", "fact=cores&value=%224%22", []string{"b"}),
		Entry("fact=virtual&value=true", "fact=virtual&value=true", []string{"a"}),
		Entry("fact=disks.1&value=sdb", "fact=disks.1&value=sdb", []string{"a"}),
		Entry("fact=disks&value=[sda,sdb]", "fact=disks&value="+url.QueryEscape(`["sda","sdb"]`), []string{"a"}),
		Entry("fact=os&value={family:Debian}", "fact=os&value="+url.QueryEscape(`{"family":"Debian"}`), []string{"c"}),
		Entry("fact=os.family&value=Windows", "fact=os.family&value=Windows", []string{}),
		// A value with text after a JSON value is a string, not that value.
		Entry("fact=cores&value=4%20x", "fact=cores&value=4%20x", []string{}),
	)

	DescribeTable("refuses a malformed query with 400",
		func(q string) {
			code, body := e.get("/v1/hosts?" + q)
			Expect(code).To(Equal(http.StatusBadRequest), "?%s: %v", q, body)
		},
		Entry("fact=os.family", "fact=os.family"),
		Entry("value=x", "value=x"),
		Entry("fact=&value=x", "fact=&value=x"),
		Entry("fact=os..family&value=x", "fact=os..family&value=x"),
		Entry("fact=os&value=x&class=y", "fact=os&value=x&class=y"),
		Entry("color=red", "color=red"),
	)
})

var _ = Describe("hosts by class", Ordered, func() {
	var e *env

	BeforeAll(func() {
		e = newEnv()
		e.catalog("a", []wire.Resource{rsrc("Class", "Profile::Base", false), rsrc("Class", "main", false), rsrc("Class", "Foo::Main", false)}, nil)
		e.catalog("b", []wire.Resource{rsrc("Class", "Profile::Web", false)}, nil)
		e.catalog("c", []wire.Resource{rsrc("Class", "Profile::Base", false)}, nil)
		e.deactivate("c")
	})

	DescribeTable("lists the matching hosts",
		func(query string, want []string) {
			Expect(field(embedded(e.mustGet("/v1/hosts?"+query), "hosts"), "certname")).To(Equal(want), "?%s", query)
		},
		Entry("class=profile::base", "class=profile::base", []string{"a"}),
		Entry("class=Profile::Base", "class=Profile::Base", []string{"a"}),
		Entry("class=::profile::base", "class=::profile::base", []string{"a"}),
		Entry("class=main", "class=main", []string{"a"}),
		Entry("class=::main", "class=::main", []string{"a"}),
		Entry("class=foo::main", "class=foo::main", []string{"a"}),
		Entry("class=profile::db", "class=profile::db", []string{}),
	)

	It("finds the class resource across hosts", func() {
		got := embedded(e.mustGet("/v1/resources?type=Class&title=Profile::Base"), "resources")
		Expect(field(got, "certname")).To(Equal([]string{"a"}), "/v1/resources?type=Class&title=Profile::Base")
		code, _ := e.get(link(got[0], "host"))
		Expect(code).To(Equal(http.StatusOK), "resource host link")
	})

	It("refuses an empty class", func() {
		code, _ := e.get("/v1/hosts?class=")
		Expect(code).To(Equal(http.StatusBadRequest))
	})
})

var _ = Describe("hosts by state", Ordered, func() {
	var e *env

	BeforeAll(func() {
		e = newEnv()
		const ttl = 24 * time.Hour
		for _, c := range []string{"x3", "x1", "x2", "both"} {
			e.catalog(c, nil, nil)
		}
		e.deactivate("both")
		Expect(e.st.Expire(context.Background(), time.Now().Add(testenv.Patience), time.Now().Add(2*ttl), ttl, func([]string) {})).To(Succeed())
		for _, c := range []string{"up", "d2", "d1"} {
			e.catalog(c, nil, nil)
		}
		e.deactivate("d2")
		e.deactivate("d1")
	})

	DescribeTable("lists the hosts in that state, sorted by certname",
		func(query string, want []string) {
			got := embedded(e.mustGet("/v1/hosts"+query), "hosts")
			Expect(field(got, "certname")).To(Equal(want), "%s", query)
		},
		Entry("no state", "", []string{"up"}),
		Entry("active", "?state=active", []string{"up"}),
		Entry("deactivated, an expired one included", "?state=deactivated", []string{"both", "d1", "d2"}),
		Entry("expired", "?state=expired", []string{"x1", "x2", "x3"}),
	)

	It("agrees with each host's own state", func() {
		for _, state := range []string{"active", "deactivated", "expired"} {
			for _, h := range embedded(e.mustGet("/v1/hosts?state="+state), "hosts") {
				Expect(e.mustGet(link(h, "self"))["state"]).To(Equal(state), "%v", h["certname"])
			}
		}
	})

	It("pages with a next link that keeps state", func() {
		page := e.mustGet("/v1/hosts?state=expired&limit=2")
		Expect(field(embedded(page, "hosts"), "certname")).To(Equal([]string{"x1", "x2"}))
		next := link(page, "next")
		Expect(next).To(ContainSubstring("state=expired"))
		page = e.mustGet(next)
		Expect(field(embedded(page, "hosts"), "certname")).To(Equal([]string{"x3"}))
		Expect(page["_links"]).NotTo(HaveKey("next"))
	})

	DescribeTable("refuses with 400",
		func(query string, fragments ...string) {
			code, body := e.get("/v1/hosts?" + query)
			Expect(code).To(Equal(http.StatusBadRequest), "?%s: %v", query, body)
			for _, f := range fragments {
				Expect(body["error"]).To(ContainSubstring(f), "?%s", query)
			}
		},
		Entry("an unknown state", "state=purged", `"purged"`, "active, deactivated or expired"),
		Entry("an empty state", "state=", "active, deactivated or expired"),
		Entry("a state in upper case", "state=Expired", "active, deactivated or expired"),
		Entry("state with fact and value", "state=expired&fact=os&value=x", "state cannot be combined"),
		Entry("state with fact alone", "state=expired&fact=os", "state cannot be combined"),
		Entry("state with value alone", "state=expired&value=x", "state cannot be combined"),
		Entry("state with class", "state=active&class=main", "state cannot be combined"),
	)
})

var _ = Describe("resources by tag", Ordered, func() {
	var e *env

	BeforeAll(func() {
		e = newEnv()
		e.catalog("a", []wire.Resource{rsrc("File", "/x", false, "web"), rsrc("File", "/y", false, "db")}, nil)
		e.catalog("b", []wire.Resource{rsrc("Service", "app", false, "web")}, nil)
	})

	// Tag search across hosts is in an internal (body digest) order.
	It("searches a tag across hosts", func() {
		got := field(embedded(e.mustGet("/v1/resources?tag=web"), "resources"), "name")
		Expect(sorted(got)).To(Equal([]string{site + "/a/File[/x]", site + "/b/Service[app]"}))
	})

	It("searches a tag on one host", func() {
		Expect(field(embedded(e.mustGet("/v1/hosts/a/resources?tag=db"), "resources"), "ref")).To(Equal([]string{"File[/y]"}))
	})

	// Puppet stores tags lower case; the queried tag matches regardless of case.
	It("matches the queried tag regardless of case across hosts", func() {
		Expect(field(embedded(e.mustGet("/v1/resources?tag=WeB"), "resources"), "name")).To(HaveLen(2))
	})

	It("matches the queried tag regardless of case on one host", func() {
		Expect(field(embedded(e.mustGet("/v1/hosts/a/resources?tag=DB"), "resources"), "ref")).To(Equal([]string{"File[/y]"}))
	})

	It("filters a host's resources by type", func() {
		Expect(field(embedded(e.mustGet("/v1/hosts/a/resources?type=File"), "resources"), "ref")).To(Equal([]string{"File[/x]", "File[/y]"}))
	})

	DescribeTable("refuses a malformed query with 400",
		func(q string) {
			code, body := e.get(q)
			Expect(code).To(Equal(http.StatusBadRequest), "GET %s: %v", q, body)
		},
		Entry("/v1/resources", "/v1/resources"),
		Entry("/v1/resources?title=x", "/v1/resources?title=x"),
		Entry("/v1/resources?tag=", "/v1/resources?tag="),
		Entry("/v1/resources?type=File&color=red", "/v1/resources?type=File&color=red"),
		Entry("/v1/hosts/a/resources?title=x", "/v1/hosts/a/resources?title=x"),
	)

	It("refuses a title without a type", func() {
		code, body := e.get("/v1/resources?tag=web&title=x")
		Expect(code).To(Equal(http.StatusBadRequest), "%v", body)
		Expect(body["error"]).To(ContainSubstring("title needs type"))
	})

	// A cursor of the right shape whose body digest is not one is refused
	// as a cursor, not failed as a server error.
	It("refuses a forged cursor as a cursor", func() {
		forged := "/v1/resources?tag=web&after=" + encodeCursor([]string{"not-a-digest", "a", "File", "/x"})
		code, body := e.get(forged)
		Expect(code).To(Equal(http.StatusBadRequest), "GET %s: %v", forged, body)
		Expect(fmt.Sprint(body["error"])).To(ContainSubstring("after"), "GET %s: %v", forged, body)
	})
})

var _ = Describe("paging", Ordered, func() {
	var (
		e    *env
		want []string
	)

	BeforeAll(func() {
		e = newEnv()
		var rs []wire.Resource
		want = nil
		for i := range 2500 {
			title := fmt.Sprintf("/f/%04d", i)
			rs = append(rs, rsrc("File", title, false, "bulk"))
			want = append(want, "File["+title+"]")
		}
		e.catalog("h", rs, nil)
		for _, c := range []string{"a", "b", "c", "d", "e"} {
			e.facts(c, `{"role":"web"}`)
		}
		for _, c := range []string{"x", "b", "d"} {
			e.catalog(c, []wire.Resource{rsrc("Class", "Web", false)}, nil)
		}
	})

	DescribeTable("a host's resources span every page in order",
		func(href string) {
			got, n := pages(e, href, "resources", "ref")
			Expect(n).To(Equal(3), href)
			Expect(got).To(Equal(want), href)
		},
		Entry("/v1/hosts/h/resources?limit=1000", "/v1/hosts/h/resources?limit=1000"),
		Entry("/v1/hosts/h/resources?limit=1000&tag=bulk", "/v1/hosts/h/resources?limit=1000&tag=bulk"),
	)

	It("pages a tag across hosts", func() {
		got, n := pages(e, "/v1/resources?tag=bulk&limit=1000", "resources", "ref")
		Expect(n).To(Equal(3))
		Expect(sorted(got)).To(Equal(want))
	})

	It("defaults the page size to 100", func() {
		Expect(embedded(e.mustGet("/v1/hosts/h/resources"), "resources")).To(HaveLen(100))
	})

	DescribeTable("pages every item exactly once",
		func(href, key string, want []string) {
			got, _ := pages(e, href, key, "certname")
			if len(want) == 0 {
				Expect(got).To(BeEmpty(), href)
				return
			}
			Expect(got).To(Equal(want), href)
		},
		Entry("/v1/hosts?limit=2", "/v1/hosts?limit=2", "hosts", []string{"a", "b", "c", "d", "e", "h", "x"}),
		Entry("/v1/hosts?limit=2&fact=role&value=web", "/v1/hosts?limit=2&fact=role&value=web", "hosts", []string{"a", "b", "c", "d", "e"}),
		Entry("/v1/hosts?limit=1&class=web", "/v1/hosts?limit=1&class=web", "hosts", []string{"b", "d", "x"}),
		Entry("/v1/hosts/x/collected-from?limit=1", "/v1/hosts/x/collected-from?limit=1", "hosts", []string{}),
		Entry("/v1/resources?limit=1&type=Class&title=Web", "/v1/resources?limit=1&type=Class&title=Web", "resources", []string{"b", "d", "x"}),
	)

	DescribeTable("refuses a bad limit or cursor with 400",
		func(q string) {
			code, body := e.get("/v1/hosts?" + q)
			Expect(code).To(Equal(http.StatusBadRequest), "/v1/hosts?%s: %v", q, body)
		},
		Entry("limit=1001", "limit=1001"),
		Entry("limit=0", "limit=0"),
		Entry("limit=x", "limit=x"),
		Entry("after=%21%21", "after=%21%21"),
		Entry("after=<cursor of the wrong shape>", "after="+encodeCursor([]string{"a", "b"})),
	)

	It("names max_page_size when the limit is above it", func() {
		code, body := e.get("/v1/hosts?limit=1001")
		Expect(code).To(Equal(http.StatusBadRequest), "%v", body)
		Expect(body["error"]).To(ContainSubstring("max_page_size"))
	})
})

var _ = Describe("collected-from and collected-by", Ordered, func() {
	var e *env

	BeforeAll(func() {
		e = newEnv()
		sshkey := func(title string, tags ...string) wire.Resource { return rsrc("Sshkey", title, true, tags...) }
		e.catalog("e1", []wire.Resource{sshkey("e1", "ssh")}, nil)
		e.catalog("e2", []wire.Resource{sshkey("e2", "ssh"), rsrc("Nagios_host", "e2", true)}, nil)
		e.catalog("e3", []wire.Resource{sshkey("e3", "other")}, nil)
		e.catalog("e4", []wire.Resource{sshkey("e4", "ssh")}, nil)
		e.deactivate("e4")
		// c collects tagged Sshkeys and every Nagios_host; every host collects all Sshkeys.
		e.catalog("c", []wire.Resource{sshkey("c", "ssh")}, nil,
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","c"]],["=","tag","ssh"]]`,
			`["and",["=","type","Nagios_host"],["=","exported",true],["not",["=","certname","c"]]]`)
		e.catalog("all", nil, nil, `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","all"]]]`)
	})

	DescribeTable("lists the related hosts",
		func(href string, want []string) {
			Expect(field(embedded(e.mustGet(href), "hosts"), "certname")).To(Equal(want), href)
		},
		Entry("/v1/hosts/c/collected-from", "/v1/hosts/c/collected-from", []string{"e1", "e2"}),
		Entry("/v1/hosts/all/collected-from", "/v1/hosts/all/collected-from", []string{"c", "e1", "e2", "e3"}),
		Entry("/v1/hosts/e1/collected-from", "/v1/hosts/e1/collected-from", []string{}),
		Entry("/v1/hosts/e1/collected-by", "/v1/hosts/e1/collected-by", []string{"all", "c"}),
		Entry("/v1/hosts/e2/collected-by", "/v1/hosts/e2/collected-by", []string{"all", "c"}),
		Entry("/v1/hosts/e3/collected-by", "/v1/hosts/e3/collected-by", []string{"all"}),
		Entry("/v1/hosts/c/collected-by", "/v1/hosts/c/collected-by", []string{"all"}),
		Entry("/v1/hosts/e4/collected-by", "/v1/hosts/e4/collected-by", []string{}),
	)

	DescribeTable("pages the related hosts in order, each once",
		func(href string, wantPages int, want []string) {
			got, n := pages(e, href, "hosts", "certname")
			Expect(got).To(Equal(want), href)
			Expect(n).To(Equal(wantPages), href)
		},
		Entry("collected-from, one a page", "/v1/hosts/all/collected-from?limit=1", 4, []string{"c", "e1", "e2", "e3"}),
		Entry("collected-from, last page full", "/v1/hosts/all/collected-from?limit=2", 2, []string{"c", "e1", "e2", "e3"}),
		Entry("collected-from, last page short", "/v1/hosts/all/collected-from?limit=3", 2, []string{"c", "e1", "e2", "e3"}),
		Entry("collected-by, one a page", "/v1/hosts/e1/collected-by?limit=1", 2, []string{"all", "c"}),
		// The host a cursor names can leave the set between two pages.
		Entry("collected-from, after a host not in the set", "/v1/hosts/all/collected-from?limit=1&after="+encodeCursor([]string{"d"}), 3, []string{"e1", "e2", "e3"}),
		Entry("collected-by, after a host not in the set", "/v1/hosts/e1/collected-by?limit=1&after="+encodeCursor([]string{"b"}), 1, []string{"c"}),
		Entry("collected-from, after every host", "/v1/hosts/all/collected-from?limit=1&after="+encodeCursor([]string{"z"}), 1, []string(nil)),
	)
})

var _ = Describe("collected-by when collectors share a filter", Ordered, func() {
	var e *env

	BeforeAll(func() {
		e = newEnv()
		e.catalog("e1", []wire.Resource{rsrc("Sshkey", "e1", true, "ssh")}, nil)
		for tag, collectors := range map[string][]string{"ssh": {"a", "c", "e"}, "other": {"b", "d"}} {
			for _, c := range collectors {
				e.catalog(c, nil, nil, fmt.Sprintf(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname",%q]],["=","tag",%q]]`, c, tag))
			}
		}
	})

	It("lists every host whose filter matches and no other", func() {
		Expect(field(embedded(e.mustGet("/v1/hosts/e1/collected-by"), "hosts"), "certname")).To(Equal([]string{"a", "c", "e"}))
	})
})

// ended is a context that has ended as far as Err says. Its Done channel
// never closes, so with modernc and mattn the store's reads still succeed and
// what is left to stop a request is the check in the filter evaluation.
// ncruces asks Err before every statement: there the store's read stops it.
type ended struct{ context.Context }

func (ended) Err() error { return context.Canceled }

var _ = Describe("a read that evaluates collection filters after its request has ended", Ordered, func() {
	var e *env

	BeforeAll(func() {
		e = newEnv()
		k := rsrc("Sshkey", "e1", true, "ssh")
		e.catalog("e1", []wire.Resource{k}, nil)
		// c holds the copy it collected, so its record stands for a member.
		e.catalog("c", []wire.Resource{k.Collected()}, nil,
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","c"]],["=","tag","ssh"]]`)
	})

	// Asked of route: read's deadline derives a context, which would not see
	// that this one has ended. What becomes of the error is "answers 503 and
	// logs at INFO when the request context has ended".
	DescribeTable("stops",
		func(href string) {
			e.mustGet(href)
			_, err := e.api.route(httptest.NewRequest(http.MethodGet, href, nil).WithContext(ended{context.Background()}))
			Expect(err).To(Or(MatchError(context.Canceled), MatchError("sqlite3: interrupted"))) // the second is ncruces's
		},
		Entry("a host's collected-from", "/v1/hosts/c/collected-from"),
		Entry("a host's collected-by", "/v1/hosts/e1/collected-by"),
		Entry("a host's resources", "/v1/hosts/c/resources"),
		Entry("a search across hosts", "/v1/resources?type=Sshkey"),
	)
})

var _ = Describe("refusals and not found", func() {
	Describe("bad requests", Ordered, func() {
		var e *env

		BeforeAll(func() {
			e = newEnv()
			e.catalog("a", []wire.Resource{rsrc("File", "/x", false)}, nil)
			e.catalog("nofacts", nil, nil)
		})

		DescribeTable("answers with the code and names the offender",
			func(method, href string, code int, fragment string) {
				got, body := e.do(method, href)
				msg, _ := body["error"].(string)
				Expect(got).To(Equal(code), "%s %s: %q", method, href, msg)
				Expect(msg).To(ContainSubstring(fragment), "%s %s", method, href)
			},
			Entry("GET /v1/hosts/nobody", "GET", "/v1/hosts/nobody", 404, "nobody"),
			Entry("GET /v1/hosts/nobody/resources", "GET", "/v1/hosts/nobody/resources", 404, "nobody"),
			Entry("GET /v1/hosts/nobody/collected-by", "GET", "/v1/hosts/nobody/collected-by", 404, "nobody"),
			Entry("GET /v1/hosts/nofacts/facts", "GET", "/v1/hosts/nofacts/facts", 404, "nofacts"),
			Entry("GET /v1/hosts/a/resources/File%5B%2Fnope%5D", "GET", "/v1/hosts/a/resources/File%5B%2Fnope%5D", 404, "File[/nope]"),
			Entry("GET /v1/hosts/a/resources/File%5B%2Fnope%5D/dependents", "GET", "/v1/hosts/a/resources/File%5B%2Fnope%5D/dependents", 404, "File[/nope]"),
			Entry("GET /v1/hosts/a/resources/File", "GET", "/v1/hosts/a/resources/File", 400, "File"),
			Entry("GET /v1/hosts/a/resources/%5Bx%5D", "GET", "/v1/hosts/a/resources/%5Bx%5D", 400, "[x]"),
			Entry("GET /v1/hosts/a/resources/File%5Bx", "GET", "/v1/hosts/a/resources/File%5Bx", 400, "File[x"),
			Entry("GET /v1/hosts/a/resources/File%5B%5D", "GET", "/v1/hosts/a/resources/File%5B%5D", 400, "File[]"),
			Entry("GET /v1/hosts/a/resources/File%5B%2Fx%5D/sideways", "GET", "/v1/hosts/a/resources/File%5B%2Fx%5D/sideways", 400, "sideways"),
			Entry("GET /v1/hosts/a/resources/File%5B%2Fx%5D/dependents/extra", "GET", "/v1/hosts/a/resources/File%5B%2Fx%5D/dependents/extra", 400, "not served"),
			Entry("GET /v1/resources?type=File&tag=%zz", "GET", "/v1/resources?type=File&tag=%zz", 400, "malformed"),
			Entry("GET /v1/hosts?limit=%zz", "GET", "/v1/hosts?limit=%zz", 400, "malformed"),
			Entry("GET /v1/hosts/a/nope", "GET", "/v1/hosts/a/nope", 400, "nope"),
			Entry("GET /v1/hosts/", "GET", "/v1/hosts/", 400, "/v1/hosts/"),
			Entry("GET /v1/hosts//facts", "GET", "/v1/hosts//facts", 400, "/v1/hosts//facts"),
			Entry("GET /v1/nope", "GET", "/v1/nope", 400, "/v1/nope"),
			Entry("GET /v1/hosts/a?x=1", "GET", "/v1/hosts/a?x=1", 400, "x"),
			Entry("POST /v1/hosts", "POST", "/v1/hosts", 405, "POST"),
			Entry("DELETE /v1/hosts/a", "DELETE", "/v1/hosts/a", 405, "DELETE"),
		)
	})

	// An inactive host is still reachable by name and says so.
	Describe("an inactive host", Ordered, func() {
		var e *env

		BeforeAll(func() {
			e = newEnv()
			e.catalog("a", []wire.Resource{rsrc("File", "/x", false)}, nil)
			e.deactivate("a")
		})

		It("is reachable by name and says deactivated", func() {
			Expect(e.mustGet("/v1/hosts/a")["state"]).To(Equal("deactivated"))
		})

		It("is not listed", func() {
			Expect(field(embedded(e.mustGet("/v1/hosts"), "hosts"), "certname")).NotTo(ContainElement("a"))
		})
	})

	// A host not heard from for node_ttl is expired.
	Describe("an expired host", Ordered, func() {
		var e *env

		BeforeAll(func() {
			e = newEnv()
			e.catalog("a", []wire.Resource{rsrc("File", "/x", false)}, nil)
			const nodeTTL = 7 * 24 * time.Hour
			Expect(e.st.Expire(context.Background(), time.Now().Add(testenv.Patience), time.Now().Add(2*nodeTTL), nodeTTL,
				func(expired []string) {
					for _, c := range expired {
						e.idx.RemoveHost(c)
					}
				})).To(Succeed())
		})

		It("is reachable by name and says expired", func() {
			Expect(e.mustGet("/v1/hosts/a")["state"]).To(Equal("expired"))
		})

		It("is not listed", func() {
			Expect(field(embedded(e.mustGet("/v1/hosts"), "hosts"), "certname")).NotTo(ContainElement("a"))
		})
	})
})

var _ = Describe("parseRef", func() {
	DescribeTable("splits a path segment into a ref",
		func(seg string, want wire.Ref, ok bool) {
			got, gotOK := parseRef(seg)
			Expect(gotOK).To(Equal(ok))
			Expect(got).To(Equal(want))
		},
		Entry("File[/etc/motd]", "File[/etc/motd]", ref("File", "/etc/motd"), true),
		Entry("Exec[echo [x]]", "Exec[echo [x]]", ref("Exec", "echo [x]"), true),
		Entry("Exec[]]", "Exec[]]", ref("Exec", "]"), true),
		Entry("Exec[[]", "Exec[[]", ref("Exec", "["), true),
		Entry("File", "File", wire.Ref{}, false),
		Entry("[x]", "[x]", wire.Ref{}, false),
		Entry("File[]", "File[]", wire.Ref{}, false),
		Entry("File[x", "File[x", wire.Ref{}, false),
		Entry("File[x]y", "File[x]y", wire.Ref{}, false),
	)
})

var _ = Describe("factPath", func() {
	DescribeTable("reads only unsigned digits after the fact name as an index",
		func(dotted string, want []any) {
			Expect(factPath(dotted)).To(Equal(want))
		},
		Entry("a numeric fact name", "0.x", []any{"0", "x"}),
		Entry("an index", "a.01", []any{"a", 1}),
		Entry("a plus sign", "a.+1", []any{"a", "+1"}),
		Entry("a minus sign", "a.-1", []any{"a", "-1"}),
	)
})

var _ = Describe("classTitle", func() {
	DescribeTable("capitalises each segment and drops a leading ::",
		func(in, want string) {
			Expect(classTitle(in)).To(Equal(want))
		},
		Entry("profile::base", "profile::base", "Profile::Base"),
		Entry("::profile::base", "::profile::base", "Profile::Base"),
		Entry("Main", "Main", "main"),
		Entry("::MAIN", "::MAIN", "main"),
		Entry("main", "main", "main"),
		Entry("::main", "::main", "main"),
		Entry("foo::main", "foo::main", "Foo::Main"),
		Entry("main::foo", "main::foo", "Main::Foo"),
		Entry("apache::mod::ssl", "apache::mod::ssl", "Apache::Mod::Ssl"),
		Entry("ünï::x", "ünï::x", "Ünï::X"),
	)
})

// mustParams is wire.ParamsOf for parameters a test knows are canonicalisable.
func mustParams(m map[string]any) wire.Params {
	p, err := wire.ParamsOf(m)
	if err != nil {
		panic(err)
	}
	return p
}

// While the store's holders index is unusable a cross-host read is refused
// as unavailable, to retry, not failed as a server error.
var _ = Describe("holders index unavailable", Ordered, func() {
	var e *env
	BeforeAll(func() {
		e = newEnv()
		k := sshkey("e1", "K")
		e.catalog("e1", []wire.Resource{k}, nil)
		main := ref("Class", "main")
		// c's elided copy of e1's key is a member, so listing Sshkeys reads
		// its holders.
		e.catalogAt("c", t0.Add(time.Minute), []wire.Resource{rsrc("Class", "main", false, "class"), k.Collected()},
			[]wire.Edge{{Source: main, Target: k.Ref(), Relationship: "contains"}},
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","c"]]]`)
		e.api.holders = func(context.Context, string, []string) (map[string][]string, error) {
			return nil, fmt.Errorf("holders query: %w", store.ErrHoldersUnavailable)
		}
	})

	It("answers 503", func() {
		code, body := e.get("/v1/resources?type=Sshkey")
		Expect(code).To(Equal(http.StatusServiceUnavailable), "%v", body)
		Expect(fmt.Sprint(body["error"])).To(ContainSubstring("retry"), "%v", body)
	})
})

var _ = Describe("a store read that fails", func() {
	var (
		e    *env
		logs *bytes.Buffer
	)

	BeforeEach(func() {
		e = newEnv()
		k := sshkey("e1", "K")
		e.catalog("e1", []wire.Resource{k}, nil)
		// c's member makes a cross-host list of Sshkeys read its holders.
		e.collector("c", 1, nil, k.Collected())
		logs = &bytes.Buffer{}
		e.api.log = slog.New(slog.NewTextHandler(logs, nil))
	})

	It("answers 500 without the error's text, which it logs at ERROR", func() {
		e.api.holders = func(context.Context, string, []string) (map[string][]string, error) {
			return nil, errors.New("disk I/O error in /var/lib/secret.db")
		}
		code, body := e.get("/v1/resources?type=Sshkey")
		Expect(code).To(Equal(http.StatusInternalServerError), "%v", body)
		Expect(body["error"]).To(ContainSubstring("/v1/resources"))
		Expect(fmt.Sprint(body)).NotTo(ContainSubstring("disk I/O"))
		Expect(fmt.Sprint(body)).NotTo(ContainSubstring("secret.db"))
		Expect(logs.String()).To(And(ContainSubstring("level=ERROR"), ContainSubstring("disk I/O error")))
	})

	It("tells the store of a read that failed on a damaged file", func() {
		var damage atomic.Int64
		e.st.OnDamage(func() { damage.Add(1) })
		repair := testenv.DamageTable(GinkgoTB(), e.st.Files()[0], "facts")
		DeferCleanup(repair)
		code, body := e.get("/v1/hosts/e1")
		Expect(code).To(Equal(http.StatusInternalServerError), "%v", body)
		Expect(damage.Load()).To(BeEquivalentTo(1))
	})

	It("answers 503 and logs at INFO when the request context has ended", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		w := httptest.NewRecorder()
		e.api.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/hosts/e1", nil).WithContext(ctx))
		Expect(w.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(w.Body.String()).To(ContainSubstring("the connection was closed"))
		Expect(logs.String()).To(And(ContainSubstring("level=INFO"), ContainSubstring("client went away"), ContainSubstring("path=/v1/hosts/e1")))
		Expect(logs.String()).NotTo(ContainSubstring("level=ERROR"))
	})

	long := strings.Repeat("h", 5000)

	It("clips a long path it answers and logs for a client that has gone", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		w := httptest.NewRecorder()
		e.api.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/hosts/"+long, nil).WithContext(ctx))
		Expect(w.Body.String()).To(ContainSubstring("(5010 bytes)"))
		Expect(w.Body.Len()).To(BeNumerically("<", 2000))
		Expect(logs.String()).To(ContainSubstring("(5010 bytes)"))
		Expect(len(logs.String())).To(BeNumerically("<", 2000))
	})

	It("clips a long path in a 500 and its log", func() {
		closed, err := store.Open(GinkgoT().TempDir(), 1, e.api.log)
		Expect(err).NotTo(HaveOccurred())
		Expect(closed.Close()).To(Succeed())
		e.api.st = closed
		logs.Reset()
		code, body := e.get("/v1/hosts/" + long)
		Expect(code).To(Equal(http.StatusInternalServerError), "%v", body)
		Expect(body["error"]).To(ContainSubstring("(5010 bytes)"))
		Expect(len(fmt.Sprint(body))).To(BeNumerically("<", 2000))
		Expect(logs.String()).To(ContainSubstring("(5010 bytes)"))
		Expect(logs.String()).NotTo(ContainSubstring(long))
	})
})

var _ = Describe("a refusal of oversized request text", Ordered, func() {
	var e *env
	BeforeAll(func() { e = newEnv() })

	long := strings.Repeat("h", 5000)

	DescribeTable("quotes only its start and length",
		func(href string, status int) {
			code, body := e.get(href)
			Expect(code).To(Equal(status), "%v", body)
			Expect(body["error"]).To(MatchRegexp(`\(\d+ bytes\)$`))
			Expect(len(fmt.Sprint(body["error"]))).To(BeNumerically("<", 1100))
		},
		Entry("a long certname", "/v1/hosts/"+long, http.StatusNotFound),
		Entry("a long parameter name", "/v1/hosts?"+long+"=1", http.StatusBadRequest),
	)
})

var _ = Describe("a max_page_size below the default page size", Ordered, func() {
	var e *env
	BeforeAll(func() {
		e = newEnv()
		e.api.cfg.MaxPageSize = 2
		e.catalog("h", []wire.Resource{rsrc("File", "/a", false), rsrc("File", "/b", false), rsrc("File", "/c", false)}, nil)
	})

	It("is the page size without limit", func() {
		got := e.mustGet("/v1/hosts/h/resources")
		Expect(embedded(got, "resources")).To(HaveLen(2))
		Expect(link(got, "next")).NotTo(BeEmpty())
	})
})

var _ = Describe("the /v1 root and methods", func() {
	var e *env
	BeforeEach(func() { e = newEnv() })

	It("links to the lists", func() {
		root := e.mustGet("/v1")
		Expect(root).To(Equal(map[string]any{"_links": map[string]any{
			"self":      map[string]any{"href": "/v1"},
			"hosts":     map[string]any{"href": "/v1/hosts"},
			"resources": map[string]any{"href": "/v1/resources{?type,title,tag,limit}", "templated": true},
		}}))
		e.mustGet(link(root, "hosts"))
		// The template's variables are parameters the search takes.
		e.mustGet("/v1/resources?type=File&title=x&limit=1")
		e.mustGet("/v1/resources?tag=x")
	})

	DescribeTable("refuses",
		func(href string) {
			code, body := e.get(href)
			Expect(code).To(Equal(http.StatusBadRequest), "GET %s: %v", href, body)
		},
		Entry("a trailing slash", "/v1/"),
		Entry("a path that only starts like /v1", "/v1x"),
		Entry("a parameter on the root", "/v1?limit=1"),
	)

	DescribeTable("answers 405 to any method but GET and HEAD",
		func(method, path string) {
			code, body := e.do(method, path)
			Expect(code).To(Equal(http.StatusMethodNotAllowed), "%v", body)
			Expect(body["error"]).To(Equal("method " + method + " on " + path + " is not supported by vx-muro"))
			req, err := http.NewRequest(method, e.srv.URL+path, nil)
			Expect(err).NotTo(HaveOccurred())
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Body.Close()).To(Succeed())
			Expect(resp.Header.Get("Allow")).To(Equal("GET, HEAD"))
		},
		Entry(nil, http.MethodPost, "/v1"),
		Entry(nil, http.MethodPut, "/v1"),
		Entry(nil, http.MethodDelete, "/v1"),
		Entry(nil, http.MethodPost, "/v1/hosts"),
		Entry(nil, http.MethodPut, "/v1/hosts"),
		Entry(nil, http.MethodDelete, "/v1/hosts"),
		Entry(nil, http.MethodPatch, "/v1/hosts"),
		Entry(nil, http.MethodOptions, "/v1/hosts"),
	)

	DescribeTable("answers HEAD like GET, without a body",
		func(path string, want int) {
			e.catalog("a", nil, nil)
			fetch := func(method string) (int, http.Header, []byte) {
				req, err := http.NewRequest(method, e.srv.URL+path, nil)
				Expect(err).NotTo(HaveOccurred())
				resp, err := http.DefaultClient.Do(req)
				Expect(err).NotTo(HaveOccurred())
				body, err := io.ReadAll(resp.Body)
				Expect(err).NotTo(HaveOccurred())
				Expect(resp.Body.Close()).To(Succeed())
				resp.Header.Del("Date")
				return resp.StatusCode, resp.Header, body
			}
			getCode, getHeader, _ := fetch(http.MethodGet)
			code, header, body := fetch(http.MethodHead)
			Expect(getCode).To(Equal(want))
			Expect(code).To(Equal(want))
			Expect(header).To(Equal(getHeader))
			Expect(body).To(BeEmpty())
		},
		Entry("the root", "/v1", http.StatusOK),
		Entry("a list", "/v1/hosts", http.StatusOK),
		Entry("a host", "/v1/hosts/a", http.StatusOK),
		Entry("an unknown host", "/v1/hosts/nobody", http.StatusNotFound),
		Entry("a refused parameter", "/v1/hosts?state=purged", http.StatusBadRequest),
	)
})

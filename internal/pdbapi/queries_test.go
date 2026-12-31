package pdbapi

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

func decodeRows(w *httptest.ResponseRecorder) []map[string]any {
	GinkgoHelper()
	Expect(w.Code).To(Equal(http.StatusOK), "body %s", w.Body)
	Expect(w.Header().Get("Content-Type")).To(Equal("application/json"))
	dec := json.NewDecoder(w.Body)
	dec.UseNumber()
	var rows []map[string]any
	Expect(dec.Decode(&rows)).To(Succeed(), "body %s", w.Body)
	Expect(rows).NotTo(BeNil(), "body is not an array: %s", w.Body)
	return rows
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func query(path, q string) string { return path + "?query=" + url.QueryEscape(q) }

// nagios is an exported Nagios_host; file and line are raw JSON.
func nagios(title, tag, file, line, addr string) string {
	return fmt.Sprintf(`{"type":"Nagios_host","title":%q,"exported":true,"tags":["nagios_host",%q],"file":%s,"line":%s,"parameters":{"address":%q}}`,
		title, tag, file, line, addr)
}

func sampleCount(h prometheus.Histogram) uint64 {
	GinkgoHelper()
	var m dto.Metric
	Expect(h.Write(&m)).To(Succeed())
	return m.GetHistogram().GetSampleCount()
}

func certnames(rows []map[string]any) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r["certname"].(string))
	}
	return out
}

// wantNodes checks that the nodes query q answers 200 with exactly the
// certnames want, in order.
func wantNodes(e *env, q string, want []string) {
	GinkgoHelper()
	w := e.get(query("/pdb/query/v4/nodes", q))
	Expect(w.Code).To(Equal(http.StatusOK), "%s: %s", q, w.Body)
	Expect(certnames(decodeRows(w))).To(Equal(want), q)
}

var _ = Describe("facts lookup", func() {
	var e *env
	BeforeEach(func() { e = newEnv(GinkgoTB()) })

	It("answers an unknown host with a 404 JSON error", func() {
		w := e.get("/pdb/query/v4/nodes/nobody.example.com/facts")
		wantError(w, http.StatusNotFound)
		Expect(strings.TrimSpace(w.Body.String())).To(Equal(`{"error":"No information is known about node nobody.example.com"}`))
	})

	It("lists a host's facts, and nothing for a known host without any", func() {
		e.mustSend("replace_facts", "5", "a", factsBody("a", 0, `{"kernel":"Linux","os":{"family":"RedHat"},"n":1.50}`))
		rows := decodeRows(e.get("/pdb/query/v4/nodes/a/facts"))
		got, err := json.Marshal(rows)
		Expect(err).NotTo(HaveOccurred())
		want := `[{"certname":"a","environment":"production","name":"kernel","value":"Linux"},` +
			`{"certname":"a","environment":"production","name":"n","value":1.50},` +
			`{"certname":"a","environment":"production","name":"os","value":{"family":"RedHat"}}]`
		Expect(string(got)).To(Equal(want))

		// A known host that is inactive, or has only a catalog, has no facts to
		// show but is not "not found" (OpenVoxDB checks the certname exists).
		e.mustSend("replace_catalog", "9", "c", catalogBody("c", 0))
		Expect(decodeRows(e.get("/pdb/query/v4/nodes/c/facts"))).To(BeEmpty(), "catalog-only host rows")
		e.mustSend("deactivate_node", "3", "a", deactivateBody("a", 5))
		Expect(decodeRows(e.get("/pdb/query/v4/nodes/a/facts"))).To(BeEmpty(), "deactivated host rows")

		wantError(e.get(query("/pdb/query/v4/nodes/c/facts", `["=","name","x"]`)), http.StatusBadRequest, "query")
	})
})

// brokenWriter is a client that is gone once the status is sent.
type brokenWriter struct{ http.ResponseWriter }

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

var _ = Describe("collection", func() {
	var e *env
	BeforeEach(func() { e = newEnv(GinkgoTB()) })

	It("counts a response it cannot deliver as an error, not as answered", func() {
		e.mustSend("replace_catalog", "9", "a.example.com", catalogBody("a.example.com", 0,
			nagios("a.example.com", "monitored", "null", "null", "10.0.0.1")))
		var buf syncBuffer
		e.api.log = slog.New(slog.NewJSONHandler(&buf, nil))
		q := `["and",["=","type","Nagios_host"],["=","exported",true],["not",["=","certname","c.example.com"]]]`
		e.h.ServeHTTP(brokenWriter{httptest.NewRecorder()}, httptest.NewRequest(http.MethodGet, query("/pdb/query/v4/resources", q), nil))
		Expect(testutil.ToFloat64(e.m.CollectionErrors)).To(Equal(1.0), "collection errors")
		Expect(sampleCount(e.m.CollectionDuration)).To(BeZero(), "counted as answered")
		Expect(buf.String()).To(And(ContainSubstring(`"level":"INFO","msg":"collection response not delivered"`),
			ContainSubstring(`"certname":"c.example.com","type":"Nagios_host","error":"broken pipe"`)))
	})

	It("collects exported resources end to end and records the query", func() {
		e.mustSend("replace_catalog", "9", "a.example.com", catalogBody("a.example.com", 0,
			nagios("a.example.com", "monitored", `"/site.pp"`, "12", "10.0.0.1"),
			nagios("a-extra", "other", "null", "null", "10.0.0.9")))
		e.mustSend("replace_catalog", "9", "b.example.com", catalogBody("b.example.com", 0,
			nagios("b.example.com", "monitored", "null", "null", "10.0.0.2")))
		e.mustSend("replace_catalog", "9", "c.example.com", catalogBody("c.example.com", 0,
			nagios("c.example.com", "monitored", "null", "null", "10.0.0.3")))

		q := `["and",["=","type","Nagios_host"],["=","exported",true],["not",["=","certname","c.example.com"]],["=","tag","monitored"]]`
		rows := decodeRows(e.get(query("/pdb/query/v4/resources", q)))

		var got []string
		for _, r := range rows {
			got = append(got, r["certname"].(string)+"|"+r["title"].(string))
		}
		Expect(got).To(Equal([]string{"a.example.com|a.example.com", "b.example.com|b.example.com"}), "collected")

		wantKeys := []string{"certname", "environment", "exported", "file", "line", "parameters", "resource", "tags", "title", "type"}
		for _, r := range rows {
			Expect(keys(r)).To(Equal(wantKeys), "row keys")
			Expect(r["exported"]).To(BeTrue(), "row = %v", r)
			Expect(r["type"]).To(Equal("Nagios_host"), "row = %v", r)
			Expect(r["environment"]).To(Equal("production"), "row = %v", r)
			Expect(r["resource"]).To(MatchRegexp(`^[0-9a-f]{64}$`), "want a body digest")
		}
		a, b := rows[0], rows[1]
		Expect(a["file"]).To(Equal("/site.pp"))
		Expect(a["line"]).To(Equal(json.Number("12")))
		Expect(b["file"]).To(BeNil(), "b file")
		Expect(b["line"]).To(BeNil(), "b line")
		Expect(a["tags"]).To(Equal([]any{"monitored", "nagios_host"}))
		Expect(a["parameters"]).To(Equal(map[string]any{"address": "10.0.0.1"}))

		Expect(e.rec.recs).To(HaveLen(1))
		r := e.rec.recs[0]
		Expect(r.certname).To(Equal("c.example.com"))
		Expect(r.typ).To(Equal("Nagios_host"))
		Expect(r.filter).To(Equal(`["=","tag","monitored"]`))
		Expect(r.digest).To(HaveLen(64))
		// The record's view gives the rows the host was sent, for the catalog
		// path's matched set.
		Expect(r.rows).To(HaveLen(len(rows)), "record keeps rows")
		for i, row := range r.rows {
			Expect(row.Certname).To(Equal(rows[i]["certname"]), "recorded row %d", i)
			Expect(row.Resource.Title).To(Equal(rows[i]["title"]), "recorded row %d", i)
			Expect(row.Digest).To(Equal(rows[i]["resource"]), "recorded row %d", i)
		}
		Expect(sampleCount(e.m.CollectionDuration)).To(Equal(uint64(1)), "collection duration samples")

		// Nothing matches: an empty array, still recorded.
		rows = decodeRows(e.get(query("/pdb/query/v4/resources",
			`["and",["=","type","Nagios_host"],["=","exported",true],["not",["=","certname","c.example.com"]],["=","title","none"]]`)))
		Expect(rows).To(BeEmpty())
		Expect(e.rec.recs).To(HaveLen(2))
	})

	DescribeTable("refuses a malformed collection query with 400, counted and not recorded",
		func(path string) {
			wantError(e.get(path), http.StatusBadRequest)
			Expect(testutil.ToFloat64(e.m.CollectionErrors)).To(Equal(1.0), "collection errors")
			Expect(e.rec.recs).To(BeEmpty(), "refused queries recorded")
		},
		Entry("empty query", query("/pdb/query/v4/resources", "")),
		Entry(`["=","type","File"]`, query("/pdb/query/v4/resources", `["=","type","File"]`)),
		Entry(`a regexp title term`, query("/pdb/query/v4/resources",
			`["and",["=","type","File"],["=","exported",true],["not",["=","certname","c"]],["~","title","x"]]`)),
		Entry("not json", query("/pdb/query/v4/resources", `not json`)),
		Entry("no query parameter", "/pdb/query/v4/resources"),
	)

	It("explains a missing query parameter", func() {
		wantError(e.get("/pdb/query/v4/resources"), http.StatusBadRequest, "query")
	})

	It("answers a collector of 1,000 alternatives, and refuses one no JSON reader takes with 400", func() {
		const env = `["and",["=","type","File"],["=","exported",true],["not",["=","certname","c"]],%s]`
		// Puppet nests a chain of "or" once for each term.
		chain := func(n int) string {
			return strings.Repeat(`["or",`, n-1) + `["=","tag","x"]` + strings.Repeat(`,["=","tag","y"]]`, n-1)
		}
		Expect(decodeRows(e.get(query("/pdb/query/v4/resources", fmt.Sprintf(env, chain(1_000)))))).To(BeEmpty())
		Expect(e.rec.recs).To(HaveLen(1))
		Expect(e.rec.recs[0].filter).To(Equal(chain(1_000)))
		wantError(e.get(query("/pdb/query/v4/resources", fmt.Sprintf(env, chain(10_001)))), http.StatusBadRequest, "not JSON")
		Expect(e.rec.recs).To(HaveLen(1), "refused query recorded")
	})

	// The host's catalog would lose the record of a collection that was
	// answered and not staged.
	It("answers 503 while the staged records leave no room, until a catalog takes some", func() {
		staging := collect.NewStaging(time.Hour, time.Now)
		e.api.rec = staging
		filled := false
		for i := 0; i < 1000 && !filled; i++ {
			f, err := collect.ParseFilter(fmt.Sprintf(`["=","title","%d%s"]`, i, strings.Repeat("x", 1<<19)))
			Expect(err).NotTo(HaveOccurred())
			filled = !staging.Record(collect.Query{Type: "Sshkey", ExcludeHost: "busy", Filter: f}, strings.Repeat("d", 64), e.idx.View("Sshkey"), nil)
		}
		Expect(filled).To(BeTrue(), "no limit on staged records")
		staged := staging.Len()

		ask := query("/pdb/query/v4/resources", fmt.Sprintf(
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","c"]],["=","title",%q]]`, strings.Repeat("y", 1<<20)))
		w := e.get(ask)
		wantError(w, http.StatusServiceUnavailable, "resources query", "c")
		Expect(w.Body.Len()).To(BeNumerically("<", 4096))
		Expect(w.Header().Get("Retry-After")).To(MatchRegexp(`^[1-9][0-9]*$`))
		Expect(testutil.ToFloat64(e.m.CollectionErrors)).To(Equal(1.0), "collection errors")
		Expect(sampleCount(e.m.CollectionDuration)).To(BeZero(), "counted as answered")
		Expect(staging.Len()).To(Equal(staged), "records staged")

		e.mustSend("replace_catalog", "9", "busy", catalogBody("busy", 0))
		Expect(staging.Len()).To(BeZero(), "records staged after the catalog")
		Expect(decodeRows(e.get(ask))).To(BeEmpty())
		Expect(staging.Len()).To(Equal(1))
	})
})

var _ = Describe("facts search", Ordered, func() {
	var e *env
	BeforeAll(func() {
		e = newEnv(GinkgoTB())
		e.mustSend("replace_facts", "5", "a", factsBody("a", 0, `{"kernel":"Linux","cores":4,"mem":1.5,"os":{"family":"RedHat"},"roles":["web","db"]}`))
		e.mustSend("replace_facts", "5", "b", factsBody("b", 0, `{"kernel":"Linux","cores":16,"mem":64,"os":{"family":"Debian"}}`))
		e.mustSend("replace_facts", "5", "c", factsBody("c", 0, `{"kernel":"Darwin","cores":"many"}`))
		e.mustSend("replace_facts", "5", "gone", factsBody("gone", 0, `{"kernel":"Linux","cores":8}`))
		e.mustSend("deactivate_node", "3", "gone", deactivateBody("gone", 5))
		e.mustSend("replace_catalog", "9", "a", catalogBody("a", 1))
	})

	DescribeTable("answers the nodes whose facts match",
		func(q string, want []string) { wantNodes(e, q, want) },
		Entry(`["and",["=",["fact","kernel"],"Linux"]]`, `["and",["=",["fact","kernel"],"Linux"]]`, []string{"a", "b"}),
		Entry(`["and",["=",["fact","os"],{"family":"RedHat"}]]`, `["and",["=",["fact","os"],{"family":"RedHat"}]]`, []string{"a"}),
		Entry(`["and",["=",["fact","roles"],"web"]]`, `["and",["=",["fact","roles"],"web"]]`, []string{}),
		Entry(`["and",["=",["fact","roles"],["web","db"]]]`, `["and",["=",["fact","roles"],["web","db"]]]`, []string{"a"}),
		Entry(`["and",[">",["fact","cores"],4]]`, `["and",[">",["fact","cores"],4]]`, []string{"b"}),
		Entry(`["and",[">=",["fact","cores"],4]]`, `["and",[">=",["fact","cores"],4]]`, []string{"a", "b"}),
		Entry(`["and",["<",["fact","cores"],16]]`, `["and",["<",["fact","cores"],16]]`, []string{"a"}),
		Entry(`["and",["<=",["fact","mem"],1.5]]`, `["and",["<=",["fact","mem"],1.5]]`, []string{"a"}),
		Entry(`["and",[">",["fact","mem"],2]]`, `["and",[">",["fact","mem"],2]]`, []string{"b"}),
		Entry(`["and",["not",["=",["fact","kernel"],"Linux"]]]`, `["and",["not",["=",["fact","kernel"],"Linux"]]]`, []string{"c"}),
		Entry(`["and",["not",["=",["fact","os"],{"family":"RedHat"}]]]`, `["and",["not",["=",["fact","os"],{"family":"RedHat"}]]]`, []string{"b", "c"}),
		Entry(`["and",["=",["fact","kernel"],"Linux"],[">",["fact","cores"],8]]`, `["and",["=",["fact","kernel"],"Linux"],[">",["fact","cores"],8]]`, []string{"b"}),
		Entry(`["and",["=",["fact","nope"],"x"]]`, `["and",["=",["fact","nope"],"x"]]`, []string{}),
		// Numbers compare numerically, as in OpenVoxDB: 4 = 4.0.
		Entry(`["and",["=",["fact","cores"],4.0]]`, `["and",["=",["fact","cores"],4.0]]`, []string{"a"}),
		Entry(`["and",["=",["fact","mem"],64.0]]`, `["and",["=",["fact","mem"],64.0]]`, []string{"b"}),
		Entry(`["and",["=",["fact","mem"],1.50]]`, `["and",["=",["fact","mem"],1.50]]`, []string{"a"}),
		Entry(`["and",["not",["=",["fact","cores"],4.0]]]`, `["and",["not",["=",["fact","cores"],4.0]]]`, []string{"b", "c"}),
		Entry(`["and",["=",["fact","cores"],"4"]]`, `["and",["=",["fact","cores"],"4"]]`, []string{}),
	)

	DescribeTable("refuses the query with 400",
		func(q string) { wantError(e.get(query("/pdb/query/v4/nodes", q)), http.StatusBadRequest) },
		Entry(`["and"]`, `["and"]`), // OpenVoxDB: 'and' takes at least one argument
		Entry(`["or",["=",["fact","kernel"],"Linux"]]`, `["or",["=",["fact","kernel"],"Linux"]]`),
		Entry(`["and",["or",["=",["fact","kernel"],"Linux"]]]`, `["and",["or",["=",["fact","kernel"],"Linux"]]]`),
		Entry(`["and",["!=",["fact","kernel"],"Linux"]]`, `["and",["!=",["fact","kernel"],"Linux"]]`),
		Entry(`["and",["not",[">",["fact","cores"],1]]]`, `["and",["not",[">",["fact","cores"],1]]]`),
		Entry(`["and",[">",["fact","cores"],"4"]]`, `["and",[">",["fact","cores"],"4"]]`),
		Entry(`["and",["=",["fact",1],"x"]]`, `["and",["=",["fact",1],"x"]]`),
		Entry(`["and",["=","certname","a"]]`, `["and",["=","certname","a"]]`),
		Entry(`["and",["=",["fact","kernel"]]]`, `["and",["=",["fact","kernel"]]]`),
		Entry(`["and"] []`, `["and"] []`),
		Entry(`{}`, `{}`),
		Entry("empty query", ``),
	)

	It("explains a missing query parameter", func() {
		wantError(e.get("/pdb/query/v4/nodes"), http.StatusBadRequest, "query")
	})

	It("takes at most 100 terms, and looks at none of a query with more", func() {
		terms := func(n int, last string) string {
			return `["and"` + strings.Repeat(`,["=",["fact","kernel"],"Linux"]`, n-1) + "," + last + "]"
		}
		wantNodes(e, terms(100, `[">",["fact","cores"],8]`), []string{"b"})
		// The last term would be refused by itself, for another reason.
		w := e.get(query("/pdb/query/v4/nodes", terms(101, `"bad"`)))
		wantError(w, http.StatusBadRequest, "101 terms", "100")
		Expect(w.Body.String()).NotTo(ContainSubstring("unsupported term"))
		wantError(e.get(query("/pdb/query/v4/nodes", terms(101, `[">",["fact","cores"],8]`))), http.StatusBadRequest, "101 terms")
	})
})

// The numeric equality specs pin "=" beyond int64: integers compare
// exactly, as SQL numeric does; an exponent beyond Postgres's limit equals
// nothing.
var _ = Describe("facts search numeric equality", Ordered, func() {
	var e *env
	BeforeAll(func() {
		e = newEnv(GinkgoTB())
		e.mustSend("replace_facts", "5", "a", factsBody("a", 0, `{"big":18446744073709551616,"huge":1e400,"neg":-1e400,"f":4.5}`))
	})

	DescribeTable("answers the nodes whose fact equals the number",
		func(q string, want []string) { wantNodes(e, q, want) },
		Entry(`["and",["=",["fact","big"],18446744073709551616]]`, `["and",["=",["fact","big"],18446744073709551616]]`, []string{"a"}),
		Entry(`["and",["=",["fact","big"],18446744073709551617]]`, `["and",["=",["fact","big"],18446744073709551617]]`, []string{}),
		Entry(`["and",["=",["fact","big"],18446744073709551616.0]]`, `["and",["=",["fact","big"],18446744073709551616.0]]`, []string{"a"}),
		Entry(`["and",["not",["=",["fact","big"],18446744073709551617]]]`, `["and",["not",["=",["fact","big"],18446744073709551617]]]`, []string{"a"}),
		Entry(`["and",["=",["fact","huge"],2e400]]`, `["and",["=",["fact","huge"],2e400]]`, []string{}),
		Entry(`["and",["=",["fact","huge"],1e400]]`, `["and",["=",["fact","huge"],1e400]]`, []string{"a"}),
		Entry(`["and",["=",["fact","neg"],-1e400]]`, `["and",["=",["fact","neg"],-1e400]]`, []string{"a"}),
		Entry(`["and",["=",["fact","huge"],1e999999999]]`, `["and",["=",["fact","huge"],1e999999999]]`, []string{}),
		Entry(`["and",["=",["fact","f"],4.50]]`, `["and",["=",["fact","f"],4.50]]`, []string{"a"}),
		Entry(`["and",["=",["fact","f"],45e-1]]`, `["and",["=",["fact","f"],45e-1]]`, []string{"a"}),
	)
})

// Whoever still reads must not take a query that failed for one answered:
// net/http answers 200 when the handler has written nothing.
var _ = Describe("a query whose request context has ended", func() {
	DescribeTable("is answered 503 and logged at INFO",
		func(what, path string, collectionErrors float64) {
			var buf syncBuffer
			e := newEnv(GinkgoTB())
			e.mustSend("replace_facts", "5", "a", factsBody("a", 0, `{"kernel":"Linux"}`))
			e.idx.Apply(store.ExportDelta{Certname: "b", Upserts: []wire.Resource{{Type: "Sshkey", Title: "b"}}})
			e.api.log = slog.New(slog.NewJSONHandler(&buf, nil))
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			w := e.do(httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
			wantError(w, http.StatusServiceUnavailable, what+" query", "the connection was closed")
			var rec map[string]any
			Expect(json.Unmarshal([]byte(buf.String()), &rec)).To(Succeed(), "want one log record, got %s", buf.String())
			Expect(rec).To(HaveKeyWithValue("level", "INFO"))
			Expect(rec).To(HaveKeyWithValue("msg", "client went away during query"))
			Expect(rec).To(HaveKeyWithValue("query", what))
			Expect(e.rec.recs).To(BeEmpty(), "collection recorded")
			Expect(testutil.ToFloat64(e.m.CollectionErrors)).To(Equal(collectionErrors), "collection errors")
		},
		Entry("facts", "facts", "/pdb/query/v4/nodes/a/facts", 0.0),
		Entry("nodes", "nodes", query("/pdb/query/v4/nodes", `["and",["=",["fact","kernel"],"Linux"]]`), 0.0),
		Entry("resources", "resources", query("/pdb/query/v4/resources", `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","a"]]]`), 1.0),
	)
})

// ended is a context that has ended as far as Err says. Its Done channel
// never closes, so the read reaches the database and fails there.
type ended struct{ context.Context }

func (ended) Err() error { return context.Canceled }

// ncruces reports such a read as "sqlite3: interrupted": the log says why the
// request ended, the same with every driver.
var _ = Describe("a query whose read fails after its request has ended", func() {
	DescribeTable("logs why the request ended, not the driver's error",
		func(what, path string) {
			var buf syncBuffer
			e := newEnv(GinkgoTB())
			e.api.log = slog.New(slog.NewJSONHandler(&buf, nil))
			db, err := sql.Open(sql.Drivers()[0], e.st.Files()[0])
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(db.Close()).To(Succeed()) })
			_, err = db.Exec(`ALTER TABLE hosts RENAME TO hosts_away`)
			Expect(err).NotTo(HaveOccurred())
			w := e.do(httptest.NewRequest(http.MethodGet, path, nil).WithContext(ended{context.Background()}))
			wantError(w, http.StatusServiceUnavailable, what+" query", "the connection was closed")
			var rec map[string]any
			Expect(json.Unmarshal([]byte(buf.String()), &rec)).To(Succeed(), "want one log record, got %s", buf.String())
			Expect(rec).To(HaveKeyWithValue("error", context.Canceled.Error()))
		},
		Entry("facts", "facts", "/pdb/query/v4/nodes/a/facts"),
		Entry("nodes", "nodes", query("/pdb/query/v4/nodes", `["and",["=",["fact","kernel"],"Linux"]]`)),
	)
})

var _ = Describe("a refusal of a very long request", func() {
	long := strings.Repeat("h", 100_000)

	DescribeTable("repeats little of it, in the answer and in the log",
		func(method, path string, code int, fragment string) {
			var buf syncBuffer
			e := newEnv(GinkgoTB())
			e.api.log = slog.New(slog.NewJSONHandler(&buf, nil))
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Method = method
			w := e.do(r)
			Expect(w.Code).To(Equal(code))
			Expect(w.Body.String()).To(ContainSubstring(fragment))
			Expect(w.Body.Len()).To(BeNumerically("<", 4096), "answer")
			Expect(len(buf.String())).To(BeNumerically("<", 4096), "log")
		},
		Entry("facts of an unknown host", "GET", "/pdb/query/v4/nodes/"+long+"/facts", http.StatusNotFound, "No information is known"),
		Entry("a term of a facts search", "GET", query("/pdb/query/v4/nodes", `["and",["~",["fact","a"],"`+long+`"]]`), http.StatusBadRequest, "unsupported term"),
		Entry("a facts search that is no conjunction", "GET", query("/pdb/query/v4/nodes", `["or","`+long+`"]`), http.StatusBadRequest, "query must be"),
		Entry("an ordering by a string", "GET", query("/pdb/query/v4/nodes", `["and",[">",["fact","a"],"`+long+`"]]`), http.StatusBadRequest, "needs a number"),
		Entry("a path", "GET", "/pdb/"+long, http.StatusBadRequest, "not supported"),
		Entry("a path under the PQL endpoint", "GET", "/pdb/query/v4/"+long, http.StatusBadRequest, "not supported"),
		Entry("a method", long, "/pdb/query/v4/nodes", http.StatusBadRequest, "method h"),
		Entry("a method on a long path", "POST", "/pdb/query/v4/nodes/"+long+"/facts", http.StatusBadRequest, "method POST"),
	)

	It("repeats little of a collecting host's name in the log", func() {
		var buf syncBuffer
		e := newEnv(GinkgoTB())
		e.api.log = slog.New(slog.NewJSONHandler(&buf, nil))
		e.api.cfg.RunInterval = time.Hour
		decodeRows(e.get(query("/pdb/query/v4/resources",
			`["and",["=","type","`+long+`"],["=","exported",true],["not",["=","certname","`+long+`"]]]`)))
		Expect(buf.String()).To(ContainSubstring("store is younger than run_interval"))
		Expect(len(buf.String())).To(BeNumerically("<", 4096))
	})
})

var _ = Describe("nodes", func() {
	It("answers rows of the OpenVoxDB node shape", func() {
		e := newEnv(GinkgoTB())
		e.mustSend("replace_facts", "5", "a", factsBody("a", 0, `{}`))
		e.mustSend("replace_catalog", "9", "b", catalogBody("b", 0))
		rows := decodeRows(e.get(query("/pdb/query/v4/nodes", `["and",["not",["=",["fact","nope"],"x"]]]`)))
		Expect(rows).To(HaveLen(2))
		wantKeys := []string{"cached_catalog_status", "catalog_environment", "catalog_timestamp", "certname", "deactivated",
			"expired", "facts_environment", "facts_timestamp", "latest_report_corrective_change", "latest_report_hash",
			"latest_report_job_id", "latest_report_noop", "latest_report_noop_pending", "latest_report_status",
			"report_environment", "report_timestamp"}
		stamp := regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`)
		for _, r := range rows {
			Expect(keys(r)).To(Equal(wantKeys))
			for _, k := range wantKeys {
				if strings.HasPrefix(k, "report_") || strings.HasPrefix(k, "latest_report") || k == "cached_catalog_status" ||
					k == "deactivated" || k == "expired" {
					Expect(r[k]).To(BeNil(), "%s", k)
				}
			}
		}
		a, b := rows[0], rows[1]
		s, _ := a["facts_timestamp"].(string)
		Expect(s).To(MatchRegexp(stamp.String()), "a = %v", a)
		Expect(a["facts_environment"]).To(Equal("production"), "a = %v", a)
		Expect(a["catalog_timestamp"]).To(BeNil(), "a = %v", a)
		Expect(a["catalog_environment"]).To(BeNil(), "a = %v", a)
		s, _ = b["catalog_timestamp"].(string)
		Expect(s).To(MatchRegexp(stamp.String()), "b = %v", b)
		Expect(b["catalog_environment"]).To(Equal("production"), "b = %v", b)
		Expect(b["facts_timestamp"]).To(BeNil(), "b = %v", b)
		Expect(b["facts_environment"]).To(BeNil(), "b = %v", b)
	})
})

// The PQL endpoint refusal: puppetdb_query POSTs there. The function
// JSON-parses whatever body comes back and never looks at the status
// (util/puppetdb.rb query_puppetdb), so a JSON error body would become the
// function's return value and the compile would carry on. A plain-text
// body, like OpenVoxDB's own query errors, makes the parse, and so the
// compile, fail with vx-muro's message.
var _ = Describe("the PQL query endpoint", func() {
	const msg = "query endpoint /pdb/query/v4 is not supported by vx-muro (no PQL)"
	var e *env
	BeforeEach(func() { e = newEnv(GinkgoTB()) })

	DescribeTable("is refused with a one-line plain-text 400",
		func(build func() *http.Request) {
			r := build()
			w := e.do(r)
			Expect(w.Code).To(Equal(http.StatusBadRequest), "%s %s", r.Method, r.URL)
			Expect(w.Header().Get("Content-Type")).To(Equal("text/plain; charset=utf-8"), "%s %s", r.Method, r.URL)
			body := w.Body.String()
			Expect(body).To(HavePrefix("query endpoint /pdb/query/v4"), "%s %s", r.Method, r.URL)
			Expect(strings.Count(body, "\n")).To(Equal(1), "%s %s: body %q, want one line naming the endpoint", r.Method, r.URL, body)
			Expect(body).To(HaveSuffix("\n"), "%s %s", r.Method, r.URL)
			Expect(json.Valid(w.Body.Bytes())).To(BeFalse(), "%s %s: body %q is JSON; puppetdb_query would return it as data", r.Method, r.URL, body)
		},
		Entry("POST with a PQL body", func() *http.Request {
			return httptest.NewRequest(http.MethodPost, "/pdb/query/v4", strings.NewReader(`{"query":"nodes[certname] {}"}`))
		}),
		Entry("GET with an AST query", func() *http.Request {
			return httptest.NewRequest(http.MethodGet, query("/pdb/query/v4", `["from","nodes"]`), nil)
		}),
		Entry("GET with a trailing slash", func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/pdb/query/v4/", nil)
		}),
	)

	It("names the endpoint in the whole body", func() {
		Expect(e.get("/pdb/query/v4").Body.String()).To(Equal(msg + "\n"))
	})
})

var _ = Describe("refusals", Ordered, func() {
	var e *env
	BeforeAll(func() { e = newEnv(GinkgoTB()) })

	DescribeTable("are 400 with a not-supported error, never 5xx or 404",
		func(method, path string) {
			w := e.do(httptest.NewRequest(method, "http://x"+path, nil))
			Expect(w.Code).To(Equal(http.StatusBadRequest), "%s %s: %s", method, path, w.Body)
			wantError(w, http.StatusBadRequest, "not supported")
		},
		Entry("GET /pdb/cmd/v1", "GET", "/pdb/cmd/v1"),
		Entry("PUT /pdb/cmd/v1", "PUT", "/pdb/cmd/v1"),
		Entry("DELETE /pdb/cmd/v1?command=replace_facts&version=5&certname=a", "DELETE", "/pdb/cmd/v1?command=replace_facts&version=5&certname=a"),
		Entry("POST /pdb/cmd/v2", "POST", "/pdb/cmd/v2"),
		Entry("POST /pdb/query/v4/resources", "POST", "/pdb/query/v4/resources"),
		Entry("HEAD /pdb/query/v4/nodes", "HEAD", "/pdb/query/v4/nodes"),
		Entry("GET /pdb/query/v4/facts", "GET", "/pdb/query/v4/facts"),
		Entry("GET /pdb/query/v4/catalogs/a", "GET", "/pdb/query/v4/catalogs/a"),
		Entry("GET /pdb/query/v4/reports", "GET", "/pdb/query/v4/reports"),
		Entry("GET /pdb/query/v4/nodes/a", "GET", "/pdb/query/v4/nodes/a"),
		Entry("GET /pdb/query/v4/nodes/facts", "GET", "/pdb/query/v4/nodes/facts"),
		Entry("GET /pdb/query/v4/nodes/", "GET", "/pdb/query/v4/nodes/"),
		Entry("GET /pdb/query/v4/nodes//facts", "GET", "/pdb/query/v4/nodes//facts"),
		Entry("GET /pdb/query/v4/nodes/a/b/facts", "GET", "/pdb/query/v4/nodes/a/b/facts"),
		Entry("GET /pdb/query/v4/nodes/a/facts/kernel", "GET", "/pdb/query/v4/nodes/a/facts/kernel"),
		Entry("POST /pdb/query/v4/nodes/a/facts", "POST", "/pdb/query/v4/nodes/a/facts"),
		Entry("GET /pdb/query/v3/resources", "GET", "/pdb/query/v3/resources"),
		Entry("GET /pdb/meta/v1/version", "GET", "/pdb/meta/v1/version"),
		Entry("GET /pdb/", "GET", "/pdb/"),
		Entry("GET /pdb", "GET", "/pdb"),
		Entry("GET /pdb/admin/v1/archive", "GET", "/pdb/admin/v1/archive"),
		Entry("OPTIONS /pdb/query/v4/resources", "OPTIONS", "/pdb/query/v4/resources"),
		Entry("GET /pdb/query/v4/resources/../nodes", "GET", "/pdb/query/v4/resources/../nodes"),
		Entry("GET /pdb/query/v4/%E2%98%83", "GET", "/pdb/query/v4/%E2%98%83"),
	)
})

var _ = Describe("the cold-store warning", func() {
	const q = `["and",["=","type","Nagios_host"],["=","exported",true],["not",["=","certname","c"]]]`
	const msg = "store is younger than run_interval; collection may be incomplete"

	DescribeTable("warns of an incomplete collection only while the store is younger than run_interval",
		func(runInterval time.Duration, want int) {
			var buf syncBuffer
			log := slog.New(slog.NewJSONHandler(&buf, nil))
			st, err := store.Open(GinkgoT().TempDir(), 4, log)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(st.Close()).To(Succeed()) })
			cfg := config.Config{WriteTimeout: testenv.Patience, MaxRequestBytes: testMax, RunInterval: runInterval}
			h, _, err := New(st, collect.NewIndex(), &fakeRecorder{}, cfg, metrics.New(prometheus.NewRegistry()), log)
			Expect(err).NotTo(HaveOccurred())
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, query("/pdb/query/v4/resources", q), nil))
			decodeRows(w)

			var warnings []map[string]any
			for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
				var rec map[string]any
				if err := json.Unmarshal([]byte(line), &rec); err == nil && rec["msg"] == msg {
					warnings = append(warnings, rec)
				}
			}
			Expect(warnings).To(HaveLen(want), "cold-store warnings; log:\n%s", buf.String())
			for _, rec := range warnings {
				Expect(rec["level"]).To(Equal("WARN"), "warning = %v", rec)
				Expect(rec["store_age"]).NotTo(BeNil(), "warning = %v", rec)
				Expect(rec["certname"]).To(Equal("c"), "warning = %v", rec)
			}
		},
		Entry("young store warns", time.Hour, 1),
		Entry("store older than run_interval is quiet", time.Nanosecond, 0),
	)
})

// syncBuffer is a bytes.Buffer safe for the store writer and handler to log into at once.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var _ = Describe("compareNumber", func() {
	const (
		two64  = "18446744073709551616"
		two64p = "18446744073709551617"
	)
	DescribeTable("orders JSON numbers exactly, and refuses what it cannot represent",
		func(a, b string, cmp int, wantOK bool) {
			bb, _ := parseExact(json.Number(b))
			c, ok := compareNumber(json.Number(a), bb)
			Expect(ok).To(Equal(wantOK), "compareNumber(%s, %s) ok", a, b)
			if ok {
				Expect(c).To(Equal(cmp), "compareNumber(%s, %s)", a, b)
			}
		},
		Entry(two64p+" vs "+two64, two64p, two64, 1, true),
		Entry(two64+" vs "+two64p, two64, two64p, -1, true),
		Entry(two64+" vs "+two64, two64, two64, 0, true),
		Entry("-"+two64p+" vs -"+two64, "-"+two64p, "-"+two64, -1, true),
		Entry("9223372036854775807 vs 9223372036854775808", "9223372036854775807", "9223372036854775808", -1, true),
		Entry("4 vs 4.0", "4", "4.0", 0, true),
		Entry("4.5 vs 4", "4.5", "4", 1, true),
		Entry("1e2 vs 99", "1e2", "99", 1, true),
		Entry(two64+" vs 1.8446744073709552e19", two64, "1.8446744073709552e19", -1, true),
		Entry("1e400 vs 1", "1e400", "1", 1, true),
		Entry("-1e400 vs 1", "-1e400", "1", -1, true),
		Entry("1e400 vs 1e400", "1e400", "1e400", 0, true),
		Entry(two64p+" vs 18446744073709551616.0", two64p, "18446744073709551616.0", 1, true),
		Entry("0.1 vs 0.10000000000000001", "0.1", "0.10000000000000001", -1, true),
		Entry("1e30 vs 1000000000000000000000000000001", "1e30", "1000000000000000000000000000001", -1, true),
		Entry("1e131072 vs 1", "1e131072", "1", 1, true),
		Entry("1e131073 vs 1", "1e131073", "1", 0, false),
		Entry("1 vs 1e999999999", "1", "1e999999999", 0, false),
		Entry("1 vs 1e-131073", "1", "1e-131073", 0, false),
	)
})

var _ = Describe("facts search numeric ordering", Ordered, func() {
	const two64, two64p = "18446744073709551616", "18446744073709551617"
	var e *env
	BeforeAll(func() {
		e = newEnv(GinkgoTB())
		e.mustSend("replace_facts", "5", "a", factsBody("a", 0, `{"big":18446744073709551616,"huge":1e400,"f":4.5}`))
	})

	DescribeTable("answers the nodes whose fact orders against the number",
		func(op, fact, value string, want []string) {
			wantNodes(e, `["and",["`+op+`",["fact","`+fact+`"],`+value+`]]`, want)
		},
		Entry("big > 2^64", ">", "big", two64, []string{}),
		Entry("big > 2^64-1", ">", "big", "18446744073709551615", []string{"a"}),
		Entry("big >= 2^64", ">=", "big", two64, []string{"a"}),
		Entry("big >= 2^64+1", ">=", "big", two64p, []string{}),
		Entry("big < 2^64+1", "<", "big", two64p, []string{"a"}),
		Entry("big < 2^64", "<", "big", two64, []string{}),
		Entry("big <= 2^64", "<=", "big", two64, []string{"a"}),
		Entry("big <= 2^64-1", "<=", "big", "18446744073709551615", []string{}),
		Entry("f > 4", ">", "f", "4", []string{"a"}),
		Entry("f < 4.5", "<", "f", "4.5", []string{}),
		Entry("f <= 45e-1", "<=", "f", "45e-1", []string{"a"}),
		Entry("huge > 1", ">", "huge", "1", []string{"a"}),
		Entry("huge >= 1e400", ">=", "huge", "1e400", []string{"a"}),
		Entry("huge < 1e400", "<", "huge", "1e400", []string{}),
		Entry("f < 1e400", "<", "f", "1e400", []string{"a"}),
		Entry("huge > 1e999999999", ">", "huge", "1e999999999", []string{}),
	)
})

// A numeric facts-search term parses its operand when the query is parsed,
// so matching a host's value parses only that value (the query is matched
// against every active host).
var _ = Describe("a fact filter", func() {
	It("parses its number once", func() {
		filters, err := parseFactSearch(`["and",[">",["fact","n"],1.5],["=",["fact","m"],2.5]]`)
		Expect(err).NotTo(HaveOccurred())
		v := json.Number("2.5")
		for _, f := range filters {
			Expect(f.match(v, true)).To(BeTrue(), "%s %v does not match %s", f.op, f.value, v)
			operand, _ := parseExact(f.value.(json.Number))
			// Parsing the host's value and comparing: what matching must cost.
			want := testing.AllocsPerRun(100, func() {
				r, _ := parseExact(v)
				r.Cmp(operand)
			})
			got := testing.AllocsPerRun(100, func() { f.match(v, true) })
			Expect(got).To(BeNumerically("<=", want), "%s: matching one value allocates %v, parsing and comparing it %v: the operand is parsed again", f.op, got, want)
		}
	})
})

// A response assembled from the rows' cached bytes is the old encoder's
// output byte for byte.
var _ = Describe("the collection response", func() {
	It("is the old encoder's output byte for byte", func() {
		fixed := map[string]store.ExportDelta{"a<&>": {Certname: "a<&>", Environment: "é\u2028", Upserts: []wire.Resource{
			{Type: "Sshkey", Title: "<b>&\u2029日本", Exported: true, Tags: []string{"g", "<t>"}, File: "/x&y.pp", Line: 7,
				Parameters: mustParams(map[string]any{"<k>": "v&\u2028", "n": map[string]any{"a": []any{json.Number("1e400"), json.Number("-0.0"), nil, true}}})},
			{Type: "Sshkey", Title: "nil", Exported: true},
			{Type: "Sshkey", Title: "empty", Exported: true, Tags: []string{}, Parameters: mustParams(map[string]any{})},
		}}}
		exports := []map[string]store.ExportDelta{fixed}
		for seed := range uint64(20) {
			exports = append(exports, randExports(rand.New(rand.NewPCG(seed, 6)), 30))
		}
		queries := []string{
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","none"]]]`,
			`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","none"]],["=","tag","g"]]`,
		}
		for i, m := range exports {
			e := newEnv(GinkgoTB())
			e.idx.Load(m)
			for _, raw := range queries {
				q, err := collect.Parse([]byte(raw))
				Expect(err).NotTo(HaveOccurred())
				rows, _, err := e.idx.View(q.Type).Collect(context.Background(), q)
				Expect(err).NotTo(HaveOccurred())
				Expect(rows).NotTo(BeEmpty(), "export set %d, %s: no rows", i, raw)
				w := e.get(query("/pdb/query/v4/resources", raw))
				Expect(w.Code).To(Equal(http.StatusOK), "body %s", w.Body)
				Expect(bytes.Equal(w.Body.Bytes(), oldEncode(rows))).To(BeTrue(), "export set %d, %s: body\n%s\nwant\n%s", i, raw, w.Body, oldEncode(rows))
				for j, r := range rows {
					one := oldEncode(rows[j : j+1])
					Expect(string(r.JSON)).To(Equal(string(one[1:len(one)-2])), "export set %d row %d JSON", i, j)
				}
			}
		}
	})
})

// oldResourceRow and oldEncode are the collection handler's encoding before
// rows carried their bytes (resourceRow and its json.Encoder loop), kept
// verbatim as the reference the cached rows must reproduce.
type oldResourceRow struct {
	Certname    string         `json:"certname"`
	Resource    string         `json:"resource"`
	Type        string         `json:"type"`
	Title       string         `json:"title"`
	Exported    bool           `json:"exported"`
	Tags        []string       `json:"tags"`
	File        *string        `json:"file"`
	Line        *int           `json:"line"`
	Environment string         `json:"environment"`
	Parameters  map[string]any `json:"parameters"`
}

func oldEncode(rows []collect.Row) []byte {
	GinkgoHelper()
	var buf bytes.Buffer
	bw := bufio.NewWriter(&buf)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	err := writeArray(bw, len(rows), func(i int) error {
		res := rows[i].Resource
		params, err := res.Parameters.Map()
		Expect(err).NotTo(HaveOccurred())
		out := oldResourceRow{
			Certname: rows[i].Certname, Resource: rows[i].Digest, Type: res.Type, Title: res.Title,
			Exported: true, Tags: res.Tags, Environment: rows[i].Environment, Parameters: params,
		}
		if out.Tags == nil {
			out.Tags = []string{}
		}
		if out.Parameters == nil {
			out.Parameters = map[string]any{}
		}
		if res.File != "" {
			out.File = &res.File
		}
		if res.Line != 0 {
			out.Line = &res.Line
		}
		return enc.Encode(out)
	})
	if err == nil {
		err = bw.Flush()
	}
	Expect(err).NotTo(HaveOccurred())
	return buf.Bytes()
}

// awkward are strings the encoder treats specially: HTML characters (not
// escaped, SetEscapeHTML(false)), U+2028/U+2029 (always escaped), quotes,
// backslashes, control characters, non-ASCII.
var awkward = []string{"<script>", "a&b", ">", "\u2028", "\u2029", "é", "日本語", `"q"`, `\`, "\t\n\x01", "🦊", "", "plain"}

func randString(rng *rand.Rand) string {
	var sb strings.Builder
	for range rng.IntN(4) {
		sb.WriteString(awkward[rng.IntN(len(awkward))])
	}
	return sb.String()
}

func randValue(rng *rand.Rand, depth int) any {
	switch n := rng.IntN(9); {
	case n == 0 && depth < 3:
		m := map[string]any{}
		for range rng.IntN(3) {
			m[randString(rng)] = randValue(rng, depth+1)
		}
		return m
	case n == 1 && depth < 3:
		var a []any
		for range rng.IntN(3) {
			a = append(a, randValue(rng, depth+1))
		}
		return a
	case n == 2:
		return []json.Number{"1e400", "-0.0", "123456789012345678901234567890", "1.50", "-3"}[rng.IntN(5)]
	case n == 3:
		return rng.IntN(2) == 0
	case n == 4:
		return nil
	default:
		return randString(rng)
	}
}

// randExports returns hosts hosts of random Sshkey exports, some tagged g.
func randExports(rng *rand.Rand, hosts int) map[string]store.ExportDelta {
	m := map[string]store.ExportDelta{}
	for h := range hosts {
		c := fmt.Sprintf("h%02d-%s", h, randString(rng))
		d := store.ExportDelta{Certname: c, Environment: randString(rng)}
		for i := range rng.IntN(4) {
			r := wire.Resource{Type: "Sshkey", Title: fmt.Sprintf("%d%s", i, randString(rng)), Exported: true}
			switch rng.IntN(3) {
			case 0: // nil tags
			case 1:
				r.Tags = []string{}
			default:
				r.Tags = []string{"sshkey", randString(rng)}
				if rng.IntN(2) == 0 {
					r.Tags = append(r.Tags, "g")
				}
			}
			switch rng.IntN(3) {
			case 0: // no parameters
			case 1:
				r.Parameters = mustParams(map[string]any{})
			default:
				params := map[string]any{}
				for range 1 + rng.IntN(4) {
					params[randString(rng)] = randValue(rng, 0)
				}
				r.Parameters = mustParams(params)
			}
			if rng.IntN(2) == 0 {
				r.File, r.Line = "/etc/"+randString(rng)+".pp", rng.IntN(5)
			}
			d.Upserts = append(d.Upserts, r)
		}
		m[c] = d
	}
	return m
}

// mustParams is wire.ParamsOf for parameters a test knows are canonicalisable.
func mustParams(m map[string]any) wire.Params {
	p, err := wire.ParamsOf(m)
	if err != nil {
		panic(err)
	}
	return p
}

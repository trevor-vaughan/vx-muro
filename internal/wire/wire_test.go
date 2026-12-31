package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"time"
	"unicode"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func fixture(name string) string {
	GinkgoHelper()
	b, err := os.ReadFile("testdata/" + name)
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

func decodeAny(s string) any {
	GinkgoHelper()
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var v any
	Expect(d.Decode(&v)).To(Succeed())
	return v
}

func mutateCatalog(f func(m map[string]any)) string {
	GinkgoHelper()
	m := decodeAny(fixture("catalog_v9.json")).(map[string]any)
	f(m)
	b, err := json.Marshal(m)
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

func decodeFixtureCatalog(name string) Catalog {
	GinkgoHelper()
	c, err := DecodeCatalog(strings.NewReader(fixture(name)))
	Expect(err).NotTo(HaveOccurred())
	return c
}

// mutatedDigest is the ContentDigest of the catalog fixture after f.
func mutatedDigest(f func(m map[string]any)) string {
	GinkgoHelper()
	c, err := DecodeCatalog(strings.NewReader(mutateCatalog(f)))
	Expect(err).NotTo(HaveOccurred())
	return c.ContentDigest()
}

// stdString is the reference: encoding/json without HTML escaping.
func stdString(s string) string {
	GinkgoHelper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	Expect(enc.Encode(s)).To(Succeed())
	return strings.TrimRight(b.String(), "\n")
}

var _ = Describe("Canonical", func() {
	It("orders keys", func() {
		got, err := Canonical(decodeAny(`{ "b": 1, "a": {"y": [true, null, "x"], "x": "é<>&"}, "A": 0 }`))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal(`{"A":0,"a":{"x":"é<>&","y":[true,null,"x"]},"b":1}`))
	})

	DescribeTable("preserves big numbers",
		func(n string) {
			got, err := Canonical(decodeAny(`{"n":` + n + `}`))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(got)).To(Equal(`{"n":` + n + `}`))
		},
		Entry("18446744073709551616", "18446744073709551616"),
		Entry("1.10", "1.10"),
		Entry("-0.0", "-0.0"),
		Entry("1E+2", "1E+2"),
	)

	It("rejects an invalid number and an unsupported type", func() {
		_, err := Canonical(json.Number("1; drop"))
		Expect(err).To(HaveOccurred(), "invalid json.Number accepted")
		_, err = Canonical(make(chan int))
		Expect(err).To(HaveOccurred(), "unsupported type accepted")
	})

	It("escapes strings, keys and string slices like encoding/json", func() {
		cases := []string{
			"", "plain", "é<>&", "quote\" back\\ slash/", "\u2028", "\u2029", "a\u2028b\u2029c",
			"\x00\x01\x07\b\t\n\v\f\r\x1e\x1f", "\x7f", "\ufeff", "\U0001F600", "\U0010FFFF",
			"\xff", "a\xc3", "\xc3\x28", "\xe2\x80", "\xed\xa0\x80", "\xf4\x90\x80\x80", "\xc0\xaf",
			"mixed \xff <\"\n",
		}
		for r := rune(0); r <= unicode.MaxRune; r++ {
			if r >= 0xD800 && r <= 0xDFFF {
				continue
			}
			cases = append(cases, string(r))
		}
		for b := 0; b < 256; b++ {
			cases = append(cases, string([]byte{'x', byte(b), 'y'}))
		}
		for _, s := range cases {
			want := stdString(s)
			got, err := Canonical(s)
			Expect(err).NotTo(HaveOccurred(), "Canonical(%q)", s)
			Expect(string(got)).To(Equal(want), "Canonical(%q)", s)
			gotKey, err := Canonical(map[string]any{s: true})
			Expect(err).NotTo(HaveOccurred(), "key %q", s)
			Expect(string(gotKey)).To(Equal("{"+want+":true}"), "key %q", s)
			gotSlice, err := Canonical([]string{s})
			Expect(err).NotTo(HaveOccurred(), "[]string{%q}", s)
			Expect(string(gotSlice)).To(Equal("["+want+"]"), "[]string{%q}", s)
		}
	})

	DescribeTable("scalar kinds match encoding/json",
		func(v any) {
			b, err := json.Marshal(v)
			Expect(err).NotTo(HaveOccurred())
			got, err := Canonical(v)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(got)).To(Equal(string(b)))
		},
		Entry("true", true),
		Entry("false", false),
		Entry("0", 0),
		Entry("-7", -7),
		Entry("1<<62", int64(1)<<62),
		Entry("1.5", 1.5),
		Entry("1e21", 1e21),
		Entry("negative zero", math.Copysign(0, -1)),
		Entry("1e-7", 1e-7),
	)

	DescribeTable("rejects a non-finite float",
		func(v float64) {
			_, err := Canonical(v)
			Expect(err).To(HaveOccurred(), "Canonical(%v) accepted", v)
		},
		Entry("NaN", math.NaN()),
		Entry("+Inf", math.Inf(1)),
		Entry("-Inf", math.Inf(-1)),
	)
})

var _ = Describe("Digest", func() {
	It("is stable and sensitive", func() {
		a, _ := Digest(decodeAny(`{"a":1,"b":2}`))
		b, _ := Digest(decodeAny(`{"b":2,"a":1}`))
		c, _ := Digest(decodeAny(`{"a":1,"b":3}`))
		Expect(a).To(Equal(b))
		Expect(a).NotTo(Equal(c))
		Expect(a).To(HaveLen(64))
	})
})

var _ = Describe("DecodeCatalog", func() {
	// catalogHead opens a valid catalog whose resources and edges follow.
	const catalogHead = `{"certname":"c","version":"1","environment":"e","producer_timestamp":"2026-12-16T10:00:00Z","producer":"p",`

	It("decodes the fixture", func() {
		c := decodeFixtureCatalog("catalog_v9.json")
		Expect(c.Certname).To(Equal("web01.example.com"))
		Expect(c.Environment).To(Equal("production"))
		Expect(c.Producer).To(Equal("puppet.example.com"))
		Expect(c.Version).To(Equal("1765900000"))
		Expect(c.CodeID).To(BeEmpty())
		Expect(c.JobID).To(BeEmpty())
		Expect(c.CatalogUUID).NotTo(BeEmpty())
		Expect(c.TransactionUUID).NotTo(BeEmpty())
		Expect(c.ProducerTimestamp.Equal(time.Date(2026, 12, 16, 10, 0, 0, 123e6, time.UTC))).To(BeTrue(), "ts %v", c.ProducerTimestamp)
		Expect(c.Resources).To(HaveLen(5))
		Expect(c.Edges).To(HaveLen(3))
		stage := c.Resources[0]
		Expect(stage.File).To(BeEmpty(), "null file")
		Expect(stage.Line).To(BeZero(), "null line")
		f := c.Resources[3]
		Expect(f.Ref().String()).To(Equal("File[/etc/motd]"))
		Expect(f.Line).To(Equal(4))
		Expect(f.Exported).To(BeFalse())
		big, ok := f.Parameters.Get("big")
		Expect(ok).To(BeTrue(), "big param missing from %s", f.Parameters.AppendCanonical(nil))
		Expect(string(big)).To(Equal("18446744073709551616"))
		Expect(c.Resources[4].Exported).To(BeTrue())
		Expect(c.Resources[4].Ref().String()).To(Equal("Exec[echo [x]]"))
		Expect(c.Edges[2].Relationship).To(Equal("notifies"))
		Expect(c.Edges[2].Source.String()).To(Equal("File[/etc/motd]"))
	})

	It("sorts and dedupes tags", func() {
		c := decodeFixtureCatalog("catalog_v9.json")
		Expect(strings.Join(c.Resources[2].Tags, ",")).To(Equal("Main,class,main"))
	})

	// A payload captured from openvoxdb-termini 8.19 on openvox-server 8.19
	// (the integration stack's web1): every resource carries Puppet's "kind"
	// (compilable_type, defined_type, unknown), and exported resources sit
	// beside Class[main] and Stage[main] edges.
	It("decodes a real terminus catalog", func() {
		c := decodeFixtureCatalog("catalog_v9_openvox8_web1.json")
		Expect(c.Certname).To(Equal("web1"))
		Expect(c.Resources).To(HaveLen(13))
		Expect(c.Edges).To(HaveLen(12))
		exported := 0
		for _, r := range c.Resources {
			if r.Exported {
				exported++
			}
			_, ok := r.Parameters.Get("kind")
			Expect(ok).To(BeFalse(), "%s: kind leaked into parameters", r.Ref())
		}
		Expect(exported).To(Equal(6))
	})

	It("keeps every resource and edge of a large catalog, in order", func() {
		const n = 1000 // well past the point where the decoder's slices regrow
		var body strings.Builder
		body.WriteString(`{"certname":"big","version":"1","environment":"e","producer_timestamp":"2026-12-16T10:00:00Z","producer":"p","resources":[`)
		for i := range n {
			fmt.Fprintf(&body, `%s{"type":"File","title":"/f%04d","tags":[],"exported":false,"parameters":{}}`, strings.Repeat(",", min(i, 1)), i)
		}
		body.WriteString(`],"edges":[`)
		for i := 1; i < n; i++ {
			fmt.Fprintf(&body, `%s{"source":{"type":"File","title":"/f%04d"},"target":{"type":"File","title":"/f%04d"},"relationship":"before"}`, strings.Repeat(",", min(i-1, 1)), i-1, i)
		}
		body.WriteString(`]}`)
		c, err := DecodeCatalog(strings.NewReader(body.String()))
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Resources).To(HaveLen(n))
		Expect(c.Edges).To(HaveLen(n - 1))
		for i, r := range c.Resources {
			Expect(r.Title).To(Equal(fmt.Sprintf("/f%04d", i)))
		}
		for i, e := range c.Edges {
			Expect(e.Source.Title).To(Equal(fmt.Sprintf("/f%04d", i)))
			Expect(e.Target.Title).To(Equal(fmt.Sprintf("/f%04d", i+1)))
		}
	})

	// Member names and parameter names are read without a string per name; a
	// name written with JSON escapes must still come out as its plain form.
	It("decodes escaped member and parameter names like plain ones", func() {
		plain := `{"certname":"c","version":"1","environment":"e","producer_timestamp":"2026-12-16T10:00:00Z","producer":"p",` +
			`"resources":[{"type":"File","title":"/a","tags":[],"exported":false,"parameters":{"owner":"root","nested":{"k":[{"k":1}]}}}],` +
			`"edges":[{"source":{"type":"File","title":"/a"},"target":{"type":"File","title":"/a"},"relationship":"before"}]}`
		escaped := `{"cert\u006eame":"c","\u0076ersion":"1","environment":"e","producer_timestamp":"2026-12-16T10:00:00Z","pro\u0064ucer":"p",` +
			`"r\u0065sources":[{"\u0074ype":"File","t\u0069tle":"/a","tags":[],"\u0065xported":false,"param\u0065ters":{"\u006fwner":"root","n\u0065sted":{"\u006b":[{"k":1}]}}}],` +
			`"edges":[{"so\u0075rce":{"typ\u0065":"File","\u0074itle":"/a"},"target":{"type":"File","title":"/a"},"relation\u0073hip":"before"}]}`
		want, err := DecodeCatalog(strings.NewReader(plain))
		Expect(err).NotTo(HaveOccurred())
		got, err := DecodeCatalog(strings.NewReader(escaped))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(want))
		_, ok := got.Resources[0].Parameters.Get("owner")
		Expect(ok).To(BeTrue())
	})

	DescribeTable("reports an unknown member name as written after unescaping",
		func(doc, want string) {
			_, err := DecodeCatalog(strings.NewReader(doc))
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("top level", `{"sur\u0070rise":1}`, `unknown key "surprise"`),
		Entry("resource", catalogHead+`"resources":[{"s\u0075rprise":1}]}`, `unknown key "surprise"`),
		Entry("edge", catalogHead+`"resources":[],"edges":[{"s\u0075rprise":1}]}`, `unknown key "surprise"`),
		Entry("edge endpoint", catalogHead+`"resources":[],"edges":[{"source":{"s\u0075rprise":1}}]}`, `unknown key "surprise"`),
		Entry("invalid UTF-8", "{\"bad\xff\":1}", "unknown key \"bad\ufffd\""),
	)

	It("rejects a duplicate resource", func() {
		s := mutateCatalog(func(m map[string]any) {
			r := m["resources"].([]any)
			m["resources"] = append(r, r[3])
		})
		_, err := DecodeCatalog(strings.NewReader(s))
		Expect(err).To(MatchError(ContainSubstring("File[/etc/motd]")))
	})

	It("rejects a dangling edge", func() {
		s := mutateCatalog(func(m map[string]any) {
			e := m["edges"].([]any)
			e[0].(map[string]any)["target"] = map[string]any{"type": "File", "title": "/nope"}
		})
		_, err := DecodeCatalog(strings.NewReader(s))
		Expect(err).To(MatchError(ContainSubstring("File[/nope]")))
	})

	It("rejects an empty certname", func() {
		_, err := DecodeCatalog(strings.NewReader(mutateCatalog(func(m map[string]any) { m["certname"] = "" })))
		Expect(err).To(MatchError(ContainSubstring(`"certname" must not be empty`)))
		_, err = DecodeFacts(strings.NewReader(`{"certname":"","environment":"e","producer_timestamp":"2026-12-16T10:00:00Z","producer":"p","values":{}}`))
		Expect(err).To(MatchError(ContainSubstring(`"certname" must not be empty`)))
		_, err = DecodeDeactivate(strings.NewReader(`{"certname":"","producer_timestamp":"2026-12-16T10:00:00Z"}`))
		Expect(err).To(MatchError(ContainSubstring(`"certname" must not be empty`)))
	})

	DescribeTable("rejects an invalid catalog",
		func(want string, f func(m map[string]any)) {
			_, err := DecodeCatalog(strings.NewReader(mutateCatalog(f)))
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("missing resources", `"resources" must be an array`, func(m map[string]any) { delete(m, "resources") }),
		Entry("missing edges", `"edges" must be an array`, func(m map[string]any) { delete(m, "edges") }),
		Entry("missing version", `"version" is required`, func(m map[string]any) { delete(m, "version") }),
		Entry("missing timestamp", `"producer_timestamp" is required`, func(m map[string]any) { delete(m, "producer_timestamp") }),
		Entry("bad timestamp", `"producer_timestamp" is not an RFC 3339 timestamp`, func(m map[string]any) { m["producer_timestamp"] = "yesterday" }),
		Entry("unknown key", `unknown key "surprise"`, func(m map[string]any) { m["surprise"] = 1 }),
		Entry("bad relationship", `edges[0]: unknown relationship "autorequire"`, func(m map[string]any) { m["edges"].([]any)[0].(map[string]any)["relationship"] = "autorequire" }),
		Entry("edge missing src", `edges[0]: "source" must be an object`, func(m map[string]any) { delete(m["edges"].([]any)[0].(map[string]any), "source") }),
		Entry("resource no type", `resources[3]: "type" must not be empty`, func(m map[string]any) { m["resources"].([]any)[3].(map[string]any)["type"] = "" }),
		Entry("resource no params", `resources[3]: "parameters" must be an object`, func(m map[string]any) { delete(m["resources"].([]any)[3].(map[string]any), "parameters") }),
		Entry("resource no tags", `resources[3]: "tags" is required`, func(m map[string]any) { delete(m["resources"].([]any)[3].(map[string]any), "tags") }),
		Entry("tags not strings", `resources[3]: "tags": must be an array of strings`, func(m map[string]any) { m["resources"].([]any)[3].(map[string]any)["tags"] = []any{1} }),
		Entry("exported not bool", `resources[3]: "exported" must be a boolean`, func(m map[string]any) { m["resources"].([]any)[3].(map[string]any)["exported"] = "yes" }),
		Entry("negative line", `resources[3]: "line" must be a non-negative integer, got -1`, func(m map[string]any) { m["resources"].([]any)[3].(map[string]any)["line"] = -1 }),
		Entry("fractional line", `resources[3]: "line" must be a non-negative integer, got 1.5`, func(m map[string]any) { m["resources"].([]any)[3].(map[string]any)["line"] = 1.5 }),
		Entry("huge line", `resources[3]: "line" must be a non-negative integer, got 1e+30`, func(m map[string]any) { m["resources"].([]any)[3].(map[string]any)["line"] = 1e30 }),
		Entry("null certname", `"certname" must be a string`, func(m map[string]any) { m["certname"] = nil }),
		Entry("kind not string", `resources[3]: "kind" must be a string`, func(m map[string]any) { m["resources"].([]any)[3].(map[string]any)["kind"] = 1 }),
		Entry("resource unknown", `resources[3]: unknown key "surprise"`, func(m map[string]any) { m["resources"].([]any)[3].(map[string]any)["surprise"] = 1 }),
	)

	DescribeTable("rejects an invalid document",
		func(want string, doc func() string) {
			_, err := DecodeCatalog(strings.NewReader(doc()))
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("not json", `invalid JSON`, func() string { return `nope` }),
		Entry("not object", `document must be a JSON object`, func() string { return `[]` }),
		Entry("trailing data", `trailing data after document`, func() string { return fixture("catalog_v9.json") + `{}` }),
		Entry("empty", `unexpected EOF`, func() string { return `` }),
	)
})

var _ = Describe("Catalog.ContentDigest", func() {
	DescribeTable("ignores volatile fields",
		func(f func(m map[string]any)) {
			Expect(mutatedDigest(f)).To(Equal(mutatedDigest(func(m map[string]any) {})))
		},
		Entry("transaction_uuid", func(m map[string]any) { m["transaction_uuid"] = "other" }),
		Entry("catalog_uuid", func(m map[string]any) { m["catalog_uuid"] = "other" }),
		Entry("version", func(m map[string]any) { m["version"] = "2" }),
		Entry("code_id", func(m map[string]any) { m["code_id"] = "urn:x" }),
		Entry("job_id", func(m map[string]any) { m["job_id"] = "7" }),
		Entry("producer_timestamp", func(m map[string]any) { m["producer_timestamp"] = "2027-01-01T00:00:00Z" }),
		Entry("reorder resources", func(m map[string]any) {
			r := m["resources"].([]any)
			r[0], r[4] = r[4], r[0]
		}),
		Entry("reorder edges", func(m map[string]any) {
			e := m["edges"].([]any)
			e[0], e[2] = e[2], e[0]
		}),
		Entry("reorder tags", func(m map[string]any) {
			m["resources"].([]any)[3].(map[string]any)["tags"] = []any{"main", "file", "class", "file"}
		}),
	)

	DescribeTable("changes with content",
		func(f func(m map[string]any)) {
			Expect(mutatedDigest(f)).NotTo(Equal(mutatedDigest(func(m map[string]any) {})))
		},
		Entry("parameter", func(m map[string]any) {
			m["resources"].([]any)[3].(map[string]any)["parameters"].(map[string]any)["mode"] = "0600"
		}),
		Entry("exported", func(m map[string]any) { m["resources"].([]any)[3].(map[string]any)["exported"] = true }),
		Entry("line", func(m map[string]any) { m["resources"].([]any)[3].(map[string]any)["line"] = 5 }),
		Entry("edge", func(m map[string]any) { m["edges"].([]any)[2].(map[string]any)["relationship"] = "before" }),
		Entry("drop edge", func(m map[string]any) { m["edges"] = m["edges"].([]any)[:2] }),
		Entry("environment", func(m map[string]any) { m["environment"] = "dev" }),
	)

	It("does not depend on the order of two edges between the same resources", func() {
		digest := func(first, second string) string {
			return mutatedDigest(func(m map[string]any) {
				edges := m["edges"].([]any)
				e := edges[0].(map[string]any)
				with := func(relationship string) map[string]any {
					return map[string]any{"source": e["source"], "target": e["target"], "relationship": relationship}
				}
				m["edges"] = append(edges[1:], with(first), with(second))
			})
		}
		Expect(digest("before", "notifies")).To(Equal(digest("notifies", "before")))
	})

	DescribeTable("known digests are unchanged",
		func(file, content, firstBody string) {
			c := decodeFixtureCatalog(file)
			Expect(c.ContentDigest()).To(Equal(content), "%s ContentDigest", file)
			Expect(c.Resources[0].BodyDigest()).To(Equal(firstBody), "%s BodyDigest", file)
		},
		Entry("catalog_v9.json", "catalog_v9.json", "d0616658fffbfdfbd9f8059885adb9d255e2ef997439f5549851eb1879ea1038", "181b1810bc5f7c0566d49a9f20479bbb055873d4eb0f45e3324af605be567142"),
		Entry("catalog_v9_openvox8_web1.json", "catalog_v9_openvox8_web1.json", "4e15062f9f76b2340177349ba700a08736892f6398fcf586fdc831899827c40a", "38bdd84f0012edcfdd1445c23a61bcd9160c1b72828d7212929e3af6a793ded3"),
	)
})

var _ = Describe("Resource", func() {
	It("distinguishes fields in the body digest", func() {
		a := Resource{Type: "File", Title: "/x", Tags: []string{"a"}}
		b := a
		b.File = "f.pp"
		da, db := a.BodyDigest(), b.BodyDigest()
		Expect(da).NotTo(Equal(db), "file not part of digest")
		Expect(a.BodyDigest()).To(Equal(da), "unstable")
	})

	It("round-trips its body", func() {
		c := decodeFixtureCatalog("catalog_v9.json")
		for _, r := range c.Resources {
			body, digest := r.Body()
			Expect(digest).To(Equal(r.BodyDigest()), "%s: Body digest != BodyDigest", r.Ref())
			back, err := DecodeResourceBody(body)
			Expect(err).NotTo(HaveOccurred(), "%s: DecodeResourceBody", r.Ref())
			_, d2 := back.Body()
			Expect(d2).To(Equal(digest), "%s: round trip changed digest", r.Ref())
			Expect(back.Exported).To(Equal(r.Exported), "%s", r.Ref())
			Expect(back.Line).To(Equal(r.Line), "%s", r.Ref())
			Expect(back.File).To(Equal(r.File), "%s", r.Ref())
		}
	})

	DescribeTable("DecodeResourceBody rejects an invalid body",
		func(want, b string) {
			_, err := DecodeResourceBody([]byte(b))
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("array", `document must be a JSON object`, `[]`),
		Entry("missing fields", `"title" is required`, `{"type":"File"}`),
		Entry("exported not bool", `"exported" must be a boolean`, `{"type":"File","title":"/x","tags":[],"exported":"no","parameters":{}}`),
		Entry("truncated", `unexpected EOF`, `{`),
	)

	// Collected is pinned to the resource OpenVox puts in a collecting
	// catalog for an export (exported_collector.rb): exported false, no file
	// or line, type, title, tags and parameters kept.
	It("has the collected form of an export", func() {
		e := Resource{Type: "Sshkey", Title: "web1", Tags: []string{"class", "sshkey"}, Exported: true,
			File: "/etc/puppetlabs/code/site.pp", Line: 7, Parameters: decodeParams(`{"key":"AAAA"}`)}
		c := e.Collected()
		want := Resource{Type: "Sshkey", Title: "web1", Tags: []string{"class", "sshkey"}, Parameters: decodeParams(`{"key":"AAAA"}`)}
		Expect(c.Type).To(Equal(want.Type))
		Expect(c.Title).To(Equal(want.Title))
		Expect(c.Exported).To(BeFalse())
		Expect(c.File).To(BeEmpty())
		Expect(c.Line).To(BeZero())
		Expect(strings.Join(c.Tags, ",")).To(Equal("class,sshkey"))
		key, _ := c.Parameters.Get("key")
		Expect(string(key)).To(Equal(`"AAAA"`))
		Expect(e.Exported).To(BeTrue(), "Collected changed its receiver: %+v", e)
		Expect(e.File).NotTo(BeEmpty(), "Collected changed its receiver: %+v", e)
		Expect(e.Line).To(Equal(7), "Collected changed its receiver: %+v", e)
		Expect(c.BodyDigest()).To(Equal(want.BodyDigest()))
	})

	// BodySum and WriteBody give Body's digest and bytes through a reused buffer.
	It("BodySum matches Body", func() {
		c := decodeFixtureCatalog("catalog_v9_openvox8_web1.json")
		var buf bytes.Buffer
		for _, r := range c.Resources {
			body, digest := r.Body()
			sum := r.BodySum(&buf)
			Expect(fmt.Sprintf("%x", sum)).To(Equal(digest), "%s", r.Ref())
			Expect(buf.Bytes()).To(Equal(body), "%s", r.Ref())
		}
	})
})

var _ = Describe("DecodeFacts", func() {
	It("decodes the fixture", func() {
		f, err := DecodeFacts(strings.NewReader(fixture("facts_v5.json")))
		Expect(err).NotTo(HaveOccurred())
		Expect(f.Certname).To(Equal("web01.example.com"))
		Expect(f.Environment).To(Equal("production"))
		Expect(f.Producer).To(Equal("puppet.example.com"))
		Expect(f.Leaves).To(HaveKeyWithValue(`["uptime_seconds"]`, "18446744073709551616"))
		Expect(f.Leaves).To(HaveKeyWithValue(`["load"]`, "0.50"))
	})

	DescribeTable("rejects invalid facts",
		func(want string, f func(m map[string]any)) {
			good := decodeAny(fixture("facts_v5.json")).(map[string]any)
			m := map[string]any{}
			for k, v := range good {
				m[k] = v
			}
			f(m)
			b, _ := json.Marshal(m)
			_, err := DecodeFacts(strings.NewReader(string(b)))
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("missing values", `"values" must be an object`, func(m map[string]any) { delete(m, "values") }),
		Entry("values not object", `"values" must be an object`, func(m map[string]any) { m["values"] = []any{} }),
		Entry("missing env", `"environment" is required`, func(m map[string]any) { delete(m, "environment") }),
		Entry("missing ts", `"producer_timestamp" is required`, func(m map[string]any) { delete(m, "producer_timestamp") }),
		Entry("missing producer", `"producer" is required`, func(m map[string]any) { delete(m, "producer") }),
		Entry("unknown key", `unknown key "x"`, func(m map[string]any) { m["x"] = 1 }),
		Entry("inventory object", `"package_inventory" must be an array`, func(m map[string]any) { m["package_inventory"] = map[string]any{} }),
	)

	DescribeTable("rejects a document that is not one JSON object",
		func(want string, doc func() string) {
			_, err := DecodeFacts(strings.NewReader(doc()))
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("not json", `invalid JSON`, func() string { return `nope` }),
		Entry("truncated", `unexpected EOF`, func() string { return `{"certname":` }),
		Entry("empty", `unexpected EOF`, func() string { return `` }),
		Entry("not object", `document must be a JSON object`, func() string { return `[]` }),
		Entry("trailing data", `trailing data after document`, func() string { return fixture("facts_v5.json") + `{}` }),
	)
})

var _ = Describe("DecodeDeactivate", func() {
	It("decodes the fixture", func() {
		d, err := DecodeDeactivate(strings.NewReader(fixture("deactivate_v3.json")))
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Certname).To(Equal("web01.example.com"))
		Expect(d.ProducerTimestamp.Equal(time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC))).To(BeTrue(), "%+v", d)
	})

	DescribeTable("rejects an invalid document",
		func(want, s string) {
			_, err := DecodeDeactivate(strings.NewReader(s))
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("missing ts", `"producer_timestamp" is required`, `{"certname":"a"}`),
		Entry("unknown key", `unknown key "x"`, `{"certname":"a","producer_timestamp":"2026-12-16T10:00:00Z","x":1}`),
		Entry("raw string", `document must be a JSON object`, `"a"`),
		Entry("not json", `invalid JSON`, `nope`),
		Entry("truncated", `unexpected EOF`, `{"certname":`),
		Entry("empty", `unexpected EOF`, ``),
		Entry("trailing data", `trailing data after document`, `{"certname":"a","producer_timestamp":"2026-12-16T10:00:00Z"}{}`),
	)

	It("accepts a document of exactly MaxDeactivateBytes and refuses one byte more", func() {
		doc := `{"certname":"a","producer_timestamp":"2026-12-16T10:00:00Z"}`
		doc += strings.Repeat(" ", MaxDeactivateBytes-len(doc))
		_, err := DecodeDeactivate(strings.NewReader(doc))
		Expect(err).NotTo(HaveOccurred())
		r := strings.NewReader(doc + strings.Repeat(" ", MaxDeactivateBytes))
		_, err = DecodeDeactivate(r)
		Expect(err).To(MatchError(ContainSubstring("too large")))
		Expect(r.Len()).To(Equal(MaxDeactivateBytes-1), "bytes left unread")
	})
})

var _ = Describe("validNumber", func() {
	DescribeTable("is strict",
		func(in string, want bool) {
			Expect(validNumber(in)).To(Equal(want), "validNumber(%q)", in)
		},
		Entry(`"0"`, "0", true), Entry(`"-0"`, "-0", true), Entry(`"7"`, "7", true), Entry(`"-12"`, "-12", true),
		Entry(`"1.5"`, "1.5", true), Entry(`"-0.0"`, "-0.0", true), Entry(`"1e5"`, "1e5", true),
		Entry(`"1E+2"`, "1E+2", true), Entry(`"1.10"`, "1.10", true),
		Entry(`"18446744073709551616"`, "18446744073709551616", true),
		Entry(`""`, "", false), Entry(`"-"`, "-", false), Entry(`"+1"`, "+1", false), Entry(`"01"`, "01", false),
		Entry(`"-01"`, "-01", false), Entry(`"00"`, "00", false),
		Entry(`" 1"`, " 1", false), Entry(`"1 "`, "1 ", false), Entry(`"1\n"`, "1\n", false), Entry(`"\t1"`, "\t1", false),
		Entry(`"1."`, "1.", false), Entry(`".5"`, ".5", false), Entry(`"1e"`, "1e", false), Entry(`"1e+"`, "1e+", false),
		Entry(`"0x10"`, "0x10", false),
		Entry(`"NaN"`, "NaN", false), Entry(`"Infinity"`, "Infinity", false), Entry(`"-Infinity"`, "-Infinity", false),
		Entry(`"1,2"`, "1,2", false), Entry(`"[1]"`, "[1]", false),
		Entry(`"1; drop"`, "1; drop", false), Entry("quoted 1", `"1"`, false), Entry(`"true"`, "true", false),
		Entry(`"null"`, "null", false),
	)
})

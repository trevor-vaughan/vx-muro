package collect

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

const prefix = `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","c.example"]]`

var _ = DescribeTable("Parse",
	func(raw, wantFilter, wantErr string) {
		q, err := Parse([]byte(raw))
		if wantErr != "" {
			Expect(err).To(HaveOccurred(), "Parse(%s) succeeded, want error containing %q", raw, wantErr)
			Expect(err.Error()).To(ContainSubstring(wantErr), "error does not quote %q", wantErr)
			return
		}
		Expect(err).NotTo(HaveOccurred())
		Expect(q.Type).To(Equal("Sshkey"))
		Expect(q.ExcludeHost).To(Equal("c.example"))
		Expect(FilterString(q.Filter)).To(Equal(wantFilter), "FilterString")
		Expect(q.Filter == nil).To(Equal(wantFilter == ""), "Filter nil")
		back, err := ParseFilter(FilterString(q.Filter))
		Expect(err).NotTo(HaveOccurred(), "ParseFilter(FilterString)")
		Expect(FilterString(back)).To(Equal(wantFilter), "ParseFilter round trip")
	},
	Entry("no filter", prefix+`]`, "", ""),
	Entry("tag", prefix+`,["=","tag","ssh"]]`, `["=","tag","ssh"]`, ""),
	Entry("tag query value lower-cased", prefix+`,["=","tag","SSH"]]`, `["=","tag","ssh"]`, ""),
	Entry("title", prefix+`,["=","title","web1"]]`, `["=","title","web1"]`, ""),
	Entry("parameter", prefix+`,["=",["parameter","ensure"],"present"]]`, `["=",["parameter","ensure"],"present"]`, ""),
	Entry("parameter object value canonicalised", prefix+`,["=",["parameter","p"],{"b":1,"a":[2]}]]`, `["=",["parameter","p"],{"a":[2],"b":1}]`, ""),
	Entry("not", prefix+`,["not",["=","tag","x"]]]`, `["not",["=","tag","x"]]`, ""),
	Entry("and/or nested", prefix+`,["and",["or",["=","tag","a"],["=","tag","b"]],["not",["=","title","t"]]]]`,
		`["and",["or",["=","tag","a"],["=","tag","b"]],["not",["=","title","t"]]]`, ""),
	Entry("or three operands", prefix+`,["or",["=","tag","a"],["=","tag","b"],["=","tag","c"]]]`,
		`["or",["=","tag","a"],["=","tag","b"],["=","tag","c"]]`, ""),
	Entry("regex op", prefix+`,["~","tag","x"]]`, "", `["~","tag","x"]`),
	Entry("certname as filter", prefix+`,["=","certname","h"]]`, "", `["=","certname","h"]`),
	Entry("missing exported", `["and",["=","type","Sshkey"],["not",["=","certname","c"]]]`, "", `["and",["=","type","Sshkey"],["not",["=","certname","c"]]]`),
	Entry("exported false", `["and",["=","type","Sshkey"],["=","exported",false],["not",["=","certname","c"]]]`, "", `["=","exported",false]`),
	Entry("extra top-level clause", prefix+`,["=","tag","a"],["=","tag","b"]]`, "", `["=","tag","b"]`),
	Entry("clauses reordered", `["and",["=","exported",true],["=","type","Sshkey"],["not",["=","certname","c"]]]`, "", `["=","exported",true]`),
	Entry("not object", `{"a":1}`, "", `{"a":1}`),
	Entry("trailing data", prefix+`] []`, "", "trailing"),
	Entry("invalid json", `["and"`, "", "query"),
	Entry("and one operand", prefix+`,["and",["=","tag","a"]]]`, "", `["and",["=","tag","a"]]`),
	Entry("not two operands", prefix+`,["not",["=","tag","a"],["=","tag","b"]]]`, "", `["not",["=","tag","a"],["=","tag","b"]]`),
	Entry("tag not string", prefix+`,["=","tag",1]]`, "", `["=","tag",1]`),
	Entry("title not string", prefix+`,["=","title",null]]`, "", `["=","title",null]`),
	Entry("parameter name not string", prefix+`,["=",["parameter",1],"x"]]`, "", `["=",["parameter",1],"x"]`),
	Entry("unknown field", prefix+`,["=","line",3]]`, "", `["=","line",3]`),
	Entry("type not string", `["and",["=","type",1],["=","exported",true],["not",["=","certname","c"]]]`, "", `["=","type",1]`),
	Entry("empty type", `["and",["=","type",""],["=","exported",true],["not",["=","certname","c"]]]`, "", `["=","type",""]`),
)

// nots is x inside n "not" operators.
func nots(n int, x string) string {
	return strings.Repeat(`["not",`, n) + x + strings.Repeat("]", n)
}

// orChain is what the terminus builds of a manifest's n tags joined by "or",
// which Puppet reads from the left: each "or" encloses those before it. The
// tags are t0, t1 and so on.
func orChain(n int) string {
	var b strings.Builder
	b.WriteString(strings.Repeat(`["or",`, n-1) + `["=","tag","t0"]`)
	for i := 1; i < n; i++ {
		fmt.Fprintf(&b, `,["=","tag","t%d"]]`, i)
	}
	return b.String()
}

// allocated is how many bytes f allocates, freed or not.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// The text is a staging key and is stored: it must never change.
var _ = DescribeTable("the canonical text of a filter",
	func(filter, want string) {
		q, err := Parse([]byte(prefix + "," + filter + "]"))
		Expect(err).NotTo(HaveOccurred())
		Expect(FilterString(q.Filter)).To(Equal(want))
	},
	Entry("tag", ` [ "=", "tag", "A\u0062<&>" ] `, `["=","tag","ab<&>"]`),
	Entry("title with escapes", `["=","title","\u0022\/\\\n\u2028\u00e9\u0001"]`, `["=","title","\"/\\\n\u2028é\u0001"]`),
	Entry("parameter with nested objects", `["=",["parameter","a\"b"],{"z":[1.50,{"y":null,"x":{"b":true,"a":-0.0}}],"A":{}}]`,
		`["=",["parameter","a\"b"],{"A":{},"z":[1.50,{"x":{"a":-0.0,"b":true},"y":null}]}]`),
	Entry("parameter with an empty list", `["=",["parameter","p"],[ ]]`, `["=",["parameter","p"],[]]`),
	Entry("not of not", `["not", ["not", ["=","tag","x"]]]`, `["not",["not",["=","tag","x"]]]`),
	Entry("joins nested to the left and right", `["or",["or",["=","tag","a"],["=","tag","b"]],["and",["=","tag","c"],["=","title","D"]]]`,
		`["or",["or",["=","tag","a"],["=","tag","b"]],["and",["=","tag","c"],["=","title","D"]]]`),
	Entry("n-ary joins", `["and",["=","tag","a"],["not",["or",["=","tag","b"],["=","tag","c"],["=","tag","d"]]],["=",["parameter","p"],1],["=","title","t"]]`,
		`["and",["=","tag","a"],["not",["or",["=","tag","b"],["=","tag","c"],["=","tag","d"]]],["=",["parameter","p"],1],["=","title","t"]]`),
)

var _ = Describe("a deeply nested filter", func() {
	It("of 1,000 alternatives parses, matches and round-trips", func() {
		text := orChain(1000)
		q, err := Parse([]byte(prefix + "," + text + "]"))
		Expect(err).NotTo(HaveOccurred())
		Expect(FilterString(q.Filter)).To(Equal(text))
		back, err := ParseFilter(text)
		Expect(err).NotTo(HaveOccurred())
		Expect(FilterString(back)).To(Equal(text))
		for _, f := range []Expr{q.Filter, back} {
			for tag, want := range map[string]bool{"t0": true, "t500": true, "t999": true, "t1000": false} {
				Expect(f.Match(res("Sshkey", "k", []string{tag}, nil))).To(Equal(want), "Match %s", tag)
				Expect(f.mayMatch(tagSet{tags: []string{tag}})).To(Equal(want), "mayMatch %s", tag)
			}
		}
	})

	// Work that copies the text once for each level allocates some 10,000
	// times its size. Tiny terms cost the most for their size, however many.
	DescribeTable("costs a small multiple of its size",
		func(filter string, accepted bool) {
			raw := []byte(prefix + "," + filter + "]")
			cost := allocated(func() {
				q, err := Parse(raw)
				if !accepted {
					Expect(err).To(HaveOccurred())
					Expect(len(err.Error())).To(BeNumerically("<", 4096), "the error repeats the filter")
					return
				}
				Expect(err).NotTo(HaveOccurred())
				text := FilterString(q.Filter)
				back, err := ParseFilter(text)
				Expect(err).NotTo(HaveOccurred())
				q.Filter.Match(wire.Resource{})
				back.mayMatch(tagSet{})
			})
			GinkgoWriter.Printf("%d bytes allocated for %d: %d times\n", cost, len(raw), cost/uint64(len(raw)))
			Expect(cost).To(BeNumerically("<", 200*len(raw)))
		},
		Entry("operators around a large tag", nots(9_900, `["=","tag","`+strings.Repeat("x", 900_000)+`"]`), true),
		Entry("a chain of 1,000 alternatives", orChain(1_000), true),
		Entry("a chain of 9,900 alternatives", orChain(9_900), true),
		Entry("arrays around a large string", `["=",["parameter","p"],`+strings.Repeat("[", 9_900)+`"`+strings.Repeat("x", 900_000)+`"`+strings.Repeat("]", 9_900)+`]`, true),
		Entry("objects around a large string", `["=",["parameter","p"],`+strings.Repeat(`{"k":`, 9_900)+`"`+strings.Repeat("x", 900_000)+`"`+strings.Repeat("}", 9_900)+`]`, true),
		Entry("operators around a form that is refused", nots(9_900, `["~","tag","`+strings.Repeat("x", 900_000)+`"]`), false),
		Entry("a refused operator around them all", `["nor",`+nots(9_900, `["=","tag","`+strings.Repeat("x", 900_000)+`"]`)+`]`, false),
	)

	DescribeTable("is refused past what encoding/json reads",
		func(filter string) {
			_, err := Parse([]byte(prefix + "," + filter + "]"))
			Expect(err).To(MatchError(ContainSubstring("not JSON")))
			_, err = ParseFilter(filter)
			Expect(err).To(MatchError(ContainSubstring("not JSON")))
		},
		Entry("operators", nots(10_001, `["=","tag","x"]`)),
		Entry("a parameter value", `["=",["parameter","p"],`+strings.Repeat("[", 10_001)+strings.Repeat("]", 10_001)+`]`),
		Entry("operators without end", strings.Repeat(`["not",`, 100_000)),
	)
})

// decodeParams decodes a JSON object the way wire does (UseNumber).
func decodeParams(s string) wire.Params {
	GinkgoHelper()
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var m map[string]any
	Expect(dec.Decode(&m)).To(Succeed())
	p, err := wire.ParamsOf(m)
	Expect(err).NotTo(HaveOccurred())
	return p
}

var _ = DescribeTable("Match",
	func(filter string, want bool) {
		r := wire.Resource{
			Type: "Sshkey", Title: "web1", Exported: true,
			Tags:       []string{"ssh", "sshkey", "web"},
			Parameters: decodeParams(`{"ensure":"present","port":1,"aliases":["a","b"],"opts":{"x":1,"y":[true]},"a\"b\\":"q","é<&>":{"k":[null]}}`),
		}
		q, err := Parse([]byte(prefix + "," + filter + "]"))
		Expect(err).NotTo(HaveOccurred(), "Parse")
		Expect(q.Filter.Match(r)).To(Equal(want), "Match")
		Expect(q.Filter.eval(r, newEntry("h", "e", r).params)).To(Equal(want), "eval with precomputed parameters")
	},
	Entry("tag member", `["=","tag","web"]`, true),
	Entry("tag absent", `["=","tag","db"]`, false),
	// As in OpenVoxDB, the queried tag is lower-cased and compared with
	// the stored tags as they are (Puppet tags are lower case).
	Entry("tag query value lower-cased", `["=","tag","Web"]`, true),
	Entry("tag query value lower-cased, absent", `["=","tag","DB"]`, false),
	Entry("title exact", `["=","title","web1"]`, true),
	Entry("title differs", `["=","title","web"]`, false),
	Entry("param string", `["=",["parameter","ensure"],"present"]`, true),
	Entry("param string differs", `["=",["parameter","ensure"],"absent"]`, false),
	Entry("param missing", `["=",["parameter","nope"],"x"]`, false),
	Entry("param missing vs null", `["=",["parameter","nope"],null]`, false),
	Entry("param number vs string", `["=",["parameter","port"],"1"]`, false),
	Entry("param number", `["=",["parameter","port"],1]`, true),
	Entry("param array vs scalar", `["=",["parameter","aliases"],"a"]`, false),
	Entry("param array exact", `["=",["parameter","aliases"],["a","b"]]`, true),
	Entry("param array order", `["=",["parameter","aliases"],["b","a"]]`, false),
	Entry("param name with escapes", `["=",["parameter","a\"b\\"],"q"]`, true),
	Entry("param name with escapes, escaped differently", `["=",["parameter","a\u0022b\u005c"],"q"]`, true),
	Entry("param name non-ASCII and HTML characters, object value", `["=",["parameter","é<&>"],{"k":[null]}]`, true),
	Entry("param object key order", `["=",["parameter","opts"],{"y":[true],"x":1}]`, true),
	Entry("not equal (not)", `["not",["=","tag","db"]]`, true),
	Entry("not of match", `["not",["=","tag","web"]]`, false),
	Entry("not missing param", `["not",["=",["parameter","nope"],"x"]]`, true),
	Entry("and true", `["and",["=","tag","web"],["=","title","web1"]]`, true),
	Entry("and false", `["and",["=","tag","web"],["=","title","x"]]`, false),
	Entry("or true", `["or",["=","tag","db"],["=","title","web1"]]`, true),
	Entry("or false", `["or",["=","tag","db"],["=","title","x"]]`, false),
	Entry("nested", `["and",["or",["=","tag","db"],["=","tag","ssh"]],["not",["=",["parameter","ensure"],"absent"]]]`, true),
	Entry("nested false", `["or",["and",["=","tag","db"],["=","tag","ssh"]],["not",["=","tag","ssh"]]]`, false),
)

var _ = Describe("FilterString", func() {
	It("renders a nil filter as empty", func() {
		Expect(FilterString(nil)).To(Equal(""))
	})
})

var _ = DescribeTable("ParseFilter refuses",
	func(raw string) {
		_, err := ParseFilter(raw)
		Expect(err).To(HaveOccurred(), "ParseFilter(%s) succeeded, want error", raw)
	},
	Entry(`[`, `[`),
	Entry(`["=","tag","a"] []`, `["=","tag","a"] []`),
	Entry(`["~","tag","a"]`, `["~","tag","a"]`),
	Entry(`{"a":1}`, `{"a":1}`),
	Entry(`"tag"`, `"tag"`),
)
